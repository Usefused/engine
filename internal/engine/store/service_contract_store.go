package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/schemacontract"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrServiceContractSnapshotNotFound = errors.New("service contract snapshot not found")
var ErrServiceContractEndpointNotFound = errors.New("service contract endpoint not found")
var ErrGenerationContractPinUnavailable = errors.New("generation_contract_pin_unavailable")
var generationContractHashPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidGenerationContractHash admits only the Registry's canonical immutable object digest format.
func ValidGenerationContractHash(hash string) bool {
	return generationContractHashPattern.MatchString(hash)
}

// A row bound keeps each JSONB statement predictable while avoiding one
// database round trip per operation. Snapshot writes therefore use exactly
// 3 + ceil(endpoints/100) + ceil(webhooks/100) DML statements.
const serviceContractSnapshotWriteBatchSize = 100

type ServiceContractSnapshot struct {
	fusedobject.ExecutionContractEnvelope
	ID                     uuid.UUID
	ServiceID              uuid.UUID
	ServiceVersionID       uuid.UUID
	Version                string
	Revision               int
	SourceHash             string
	GenerationContractHash string
	ContractHash           string
	Status                 string
	ServiceMetadata        fusedobject.ServiceMetadata
	Endpoints              []fusedobject.Endpoint
	Webhooks               []fusedobject.Webhook
	FetchedAt              time.Time
	RefreshedAt            time.Time
	LastRefreshError       string
}

type serviceContractHashInput struct {
	ContractVersion      int                         `json:"contract_version"`
	RequiredCapabilities []string                    `json:"required_capabilities"`
	ServiceMetadata      fusedobject.ServiceMetadata `json:"service_metadata"`
	Endpoints            []fusedobject.Endpoint      `json:"endpoints"`
	Webhooks             []fusedobject.Webhook       `json:"webhooks"`
}

type serviceContractEndpointRow struct {
	EndpointID     uuid.UUID       `json:"endpoint_id"`
	Surface        string          `json:"surface"`
	Name           string          `json:"name"`
	Method         string          `json:"method"`
	Path           string          `json:"path"`
	NormalizedPath string          `json:"normalized_path"`
	StableKey      *string         `json:"stable_key,omitempty"`
	OperationJSON  json.RawMessage `json:"operation_json"`
}

type serviceContractWebhookRow struct {
	WebhookID   uuid.UUID       `json:"webhook_id"`
	Name        string          `json:"name"`
	Method      string          `json:"method"`
	WebhookJSON json.RawMessage `json:"webhook_json"`
}

// ServiceContractEndpointSelection is the database-facing portion of one app
// selection. SelectionIndex preserves the app's declared order without making
// the store understand SDK/MCP wire models.
type ServiceContractEndpointSelection struct {
	SelectionIndex   int         `json:"selection_index"`
	ServiceID        uuid.UUID   `json:"service_id"`
	ServiceVersionID uuid.UUID   `json:"service_version_id"`
	SelectAll        bool        `json:"select_all"`
	EndpointIDs      []uuid.UUID `json:"endpoint_ids"`
	OperationNames   []string    `json:"operation_names,omitempty"`
	// EndpointNames narrows this selection independently from every other
	// selection in the batch. Unified bindings need this because two services
	// may expose the same operationId without admitting either service's other
	// selected operations into the result set.
	EndpointNames []string `json:"endpoint_names,omitempty"`
}

// ServiceContractEndpointMatch contains only rows already intersected by the
// app selection and optional token allowlist in PostgreSQL.
type ServiceContractEndpointMatch struct {
	SelectionIndex int
	Endpoint       fusedobject.Endpoint
}

// ServiceContractWebhookSelection is the database-facing webhook selector for
// one app selection.
type ServiceContractWebhookSelection struct {
	SelectionIndex   int         `json:"selection_index"`
	ServiceID        uuid.UUID   `json:"service_id"`
	ServiceVersionID uuid.UUID   `json:"service_version_id"`
	SelectAll        bool        `json:"select_all"`
	WebhookIDs       []uuid.UUID `json:"webhook_ids,omitempty"`
	WebhookNames     []string    `json:"webhook_names,omitempty"`
}

// ServiceContractWebhookMatch contains one selected immutable webhook contract
// alongside its owning service name from the snapshot metadata.
type ServiceContractWebhookMatch struct {
	SelectionIndex int
	ServiceName    string
	Webhook        fusedobject.Webhook
}

// ServiceContractWebhookSelectionBatchStore exposes set-based webhook contract
// lookup for OpenAPI export and discovery callers.
type ServiceContractWebhookSelectionBatchStore interface {
	ListServiceContractWebhooksForSelections(ctx context.Context, selections []ServiceContractWebhookSelection) ([]ServiceContractWebhookMatch, error)
}

// ServiceContractMetadataRef identifies one immutable service contract
// snapshot without exposing SDK wire models to the persistence layer.
type ServiceContractMetadataRef struct {
	ServiceID        uuid.UUID
	ServiceVersionID uuid.UUID
}

// ServiceContractMetadataBatchStore resolves metadata for an app scope in one
// set-based read so cold runtime initialization does not scale query count with
// the number of selected services.
type ServiceContractMetadataBatchStore interface {
	ListServiceContractMetadata(ctx context.Context, refs []ServiceContractMetadataRef) (map[ServiceContractMetadataRef]*fusedobject.ServiceMetadata, error)
}

// ServiceContractSurfaceEndpointStore exposes surface-scoped operation lookup ("", "mcp", or "a2a")
// so multi-surface services can expose identical operation names across REST/GraphQL, MCP, and A2A without collisions.
type ServiceContractSurfaceEndpointStore interface {
	GetServiceContractEndpointBySurfaceAndName(ctx context.Context, serviceID, serviceVersionID uuid.UUID, surface, endpointName string) (*fusedobject.Endpoint, error)
}

// EndpointOperationSurface returns the canonical runtime surface segment ("mcp", "a2a", or "" for primary contracts) for ep.
func EndpointOperationSurface(ep fusedobject.Endpoint) string {
	// Classify secondary MCP and A2A surfaces strictly by canonical provider_protocol.
	switch strings.ToLower(strings.TrimSpace(ep.ProviderProtocol)) {
	case "mcp":
		return "mcp"
	case "a2a":
		return "a2a"
	default:
		return ""
	}
}

// LookupServiceContractEndpointBySurface resolves one contract endpoint matching both surface ("", "mcp", or "a2a")
// and endpointName, preferring O(1) surface-indexed lookup when supported and falling back to a surface-filtered scan on mocks.
func LookupServiceContractEndpointBySurface(
	ctx context.Context,
	contractStore ServiceContractSnapshotStore,
	serviceID, serviceVersionID uuid.UUID,
	surface, endpointName string,
) (*fusedobject.Endpoint, error) {
	normSurface := strings.ToLower(strings.TrimSpace(surface))
	// Prefer O(1) surface-indexed lookup whenever the backing store implements ServiceContractSurfaceEndpointStore.
	if surfaceStore, ok := contractStore.(ServiceContractSurfaceEndpointStore); ok {
		return surfaceStore.GetServiceContractEndpointBySurfaceAndName(ctx, serviceID, serviceVersionID, normSurface, endpointName)
	}
	ep, err := contractStore.GetServiceContractEndpointByName(ctx, serviceID, serviceVersionID, endpointName)
	// Return matched endpoint only when its surface matches the caller's requested surface.
	if err == nil && ep != nil && EndpointOperationSurface(*ep) == normSurface {
		return ep, nil
	}
	// Propagate genuine storage errors distinct from surface mismatches or missing rows.
	if err != nil && !errors.Is(err, ErrServiceContractEndpointNotFound) {
		return nil, err
	}
	// Scan ListServiceContractOperations when a non-SQL store holds colliding names across surfaces.
	allOps, listErr := contractStore.ListServiceContractOperations(ctx, serviceID, serviceVersionID)
	// Propagate unexpected list failures fail-closed while treating missing snapshots as not found.
	if listErr != nil && !errors.Is(listErr, ErrServiceContractSnapshotNotFound) {
		return nil, listErr
	}
	for i := range allOps {
		// Admit only an exact match on both canonical operation name and surface.
		if allOps[i].Name == endpointName && EndpointOperationSurface(allOps[i]) == normSurface {
			matched := allOps[i]
			return &matched, nil
		}
	}
	return nil, ErrServiceContractEndpointNotFound
}
// ServiceContractEndpointSelectionBatchStore exposes only the set-based
// operation projection needed by read-only app initialization callers.
type ServiceContractEndpointSelectionBatchStore interface {
	ListServiceContractEndpointsForSelections(ctx context.Context, selections []ServiceContractEndpointSelection, endpointNames []string) ([]ServiceContractEndpointMatch, error)
}

type ServiceContractSnapshotStore interface {
	UpsertServiceContractSnapshot(ctx context.Context, snapshot ServiceContractSnapshot) (*ServiceContractSnapshot, error)
	GetServiceContractMetadata(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*fusedobject.ServiceMetadata, error)
	GetServiceContractEndpointByName(ctx context.Context, serviceID, serviceVersionID uuid.UUID, endpointName string) (*fusedobject.Endpoint, error)
	ListServiceContractEndpointsByNames(ctx context.Context, serviceID, serviceVersionID uuid.UUID, endpointNames []string) ([]fusedobject.Endpoint, error)
	ListServiceContractEndpointsForSelections(ctx context.Context, selections []ServiceContractEndpointSelection, endpointNames []string) ([]ServiceContractEndpointMatch, error)
	ListServiceContractEndpointsByIDs(ctx context.Context, serviceID, serviceVersionID uuid.UUID, endpointIDs []uuid.UUID) ([]fusedobject.Endpoint, error)
	ListServiceContractOperations(ctx context.Context, serviceID, serviceVersionID uuid.UUID) ([]fusedobject.Endpoint, error)
}

// UpsertServiceContractSnapshot prepares all rows before opening the transaction
// so validation cannot leave a partially replaced executable snapshot.
func (s *postgresStore) UpsertServiceContractSnapshot(ctx context.Context, snapshot ServiceContractSnapshot) (*ServiceContractSnapshot, error) {
	prepared, metadataJSON, err := prepareServiceContractSnapshot(snapshot)
	if err != nil {
		return nil, err
	}
	endpointRows, err := prepareServiceContractEndpointRows(prepared.Endpoints)
	if err != nil {
		return nil, err
	}
	webhookRows, err := prepareServiceContractWebhookRows(prepared.Webhooks)
	if err != nil {
		return nil, err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("upsert service contract snapshot: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	saved, err := replaceServiceContractSnapshotRows(ctx, tx, prepared, metadataJSON, endpointRows, webhookRows)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("upsert service contract snapshot: commit: %w", err)
	}
	return saved, nil
}

// prepareServiceContractSnapshot admits both runtime semantics and any supplied immutable generation identity before persistence.
func prepareServiceContractSnapshot(snapshot ServiceContractSnapshot) (ServiceContractSnapshot, []byte, error) {
	prepared, err := ValidateServiceContractSnapshot(snapshot)
	// Validation owns canonicalization and hashing so preflight and persistence cannot drift.
	if err != nil {
		return snapshot, nil, err
	}
	snapshot = prepared
	metadataJSON, err := json.Marshal(snapshot.ServiceMetadata)
	// Persistence accepts only a fully encoded, validated metadata document.
	if err != nil {
		return snapshot, nil, fmt.Errorf("marshal service metadata: %w", err)
	}
	return snapshot, metadataJSON, nil
}

// ValidateServiceContractSnapshot admits and hashes a complete snapshot without opening a transaction or writing local state.
func ValidateServiceContractSnapshot(snapshot ServiceContractSnapshot) (ServiceContractSnapshot, error) {
	// Older runtime snapshots may remain executable, but a malformed new pin must never become generation authority.
	if snapshot.GenerationContractHash != "" && !ValidGenerationContractHash(snapshot.GenerationContractHash) {
		return snapshot, ErrGenerationContractPinUnavailable
	}
	envelope, err := fusedobject.CanonicalExecutionContractEnvelope(snapshot.ExecutionContractEnvelope)
	// Unsupported runtime semantics cannot be rescued by a valid storage reference.
	if err != nil {
		return snapshot, fmt.Errorf("service contract snapshot: %w", err)
	}
	snapshot.ExecutionContractEnvelope = envelope
	// Storage identity remains part of admission because the validated hash must bind the exact immutable pin.
	if err := validateServiceContractSnapshotIdentity(snapshot); err != nil {
		return snapshot, err
	}
	// Child keys are checked before hashing so preflight catches the same conflicts as PostgreSQL persistence.
	if err := validateServiceContractChildIdentity(snapshot.Endpoints, snapshot.Webhooks); err != nil {
		return snapshot, err
	}
	// Only omitted status receives the ordinary newly activated state.
	if snapshot.Status == "" {
		snapshot.Status = "active"
	}
	// Recompute locally on every write so a caller cannot carry forward a hash
	// that predates newly negotiated execution semantics.
	hash, err := serviceContractHash(snapshot)
	// A hash failure means the complete contract cannot be admitted atomically.
	if err != nil {
		return snapshot, err
	}
	snapshot.ContractHash = hash
	return snapshot, nil
}

// replaceServiceContractSnapshotRows replaces metadata and child surfaces in one
// transaction so readers never observe operations from a different revision.
func replaceServiceContractSnapshotRows(
	ctx context.Context,
	tx pgx.Tx,
	snapshot ServiceContractSnapshot,
	metadataJSON []byte,
	endpointRows []serviceContractEndpointRow,
	webhookRows []serviceContractWebhookRow,
) (*ServiceContractSnapshot, error) {
	var snapshotID uuid.UUID
	var fetchedAt, refreshedAt time.Time
	err := tx.QueryRow(ctx, `
		INSERT INTO fused_service_contract_snapshots (
			service_id, service_version_id, version, contract_version, required_capabilities, revision, source_hash,
			contract_hash, contract_status, service_metadata, last_refresh_error, generation_contract_hash
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		ON CONFLICT (service_version_id) DO UPDATE SET
			service_id = EXCLUDED.service_id,
			version = EXCLUDED.version,
			contract_version = EXCLUDED.contract_version,
			required_capabilities = EXCLUDED.required_capabilities,
			revision = EXCLUDED.revision,
			source_hash = EXCLUDED.source_hash,
			generation_contract_hash = EXCLUDED.generation_contract_hash,
			contract_hash = EXCLUDED.contract_hash,
			contract_status = EXCLUDED.contract_status,
			service_metadata = EXCLUDED.service_metadata,
			refreshed_at = NOW(),
			last_refresh_error = EXCLUDED.last_refresh_error
		RETURNING id, contract_version, required_capabilities, fetched_at, refreshed_at`,
		snapshot.ServiceID, snapshot.ServiceVersionID, snapshot.Version,
		snapshot.ContractVersion, snapshot.RequiredCapabilities, snapshot.Revision,
		snapshot.SourceHash, snapshot.ContractHash, snapshot.Status, metadataJSON, snapshot.LastRefreshError, snapshot.GenerationContractHash,
	).Scan(&snapshotID, &snapshot.ContractVersion, &snapshot.RequiredCapabilities, &fetchedAt, &refreshedAt)
	// Metadata and the generation pin must be durably prepared before replacing child rows.
	if err != nil {
		return nil, fmt.Errorf("upsert service contract snapshot: %w", err)
	}
	// Endpoint replacement shares the transaction so revision identity cannot drift from executable operations.
	if err := replaceServiceContractEndpoints(ctx, tx, snapshotID, endpointRows); err != nil {
		return nil, err
	}
	// Webhook selection authority must commit at the same revision as the generation bundle reference.
	if err := replaceServiceContractWebhooks(ctx, tx, snapshotID, webhookRows); err != nil {
		return nil, err
	}

	snapshot.ID = snapshotID
	snapshot.FetchedAt = fetchedAt
	snapshot.RefreshedAt = refreshedAt
	return &snapshot, nil
}

// validateServiceContractSnapshotIdentity rejects incomplete local pin identity separately from semantic contract checks.
func validateServiceContractSnapshotIdentity(snapshot ServiceContractSnapshot) error {
	// The canonical envelope must be rechecked at the store boundary even when a transport mapper already admitted it.
	if err := fusedobject.ValidateExecutionContractEnvelope(snapshot.ExecutionContractEnvelope); err != nil {
		return fmt.Errorf("service contract snapshot: %w", err)
	}
	// A snapshot without a service cannot be selected or safely replaced.
	if snapshot.ServiceID == uuid.Nil {
		return errors.New("service contract snapshot requires service_id")
	}
	// Version identity is the immutable local lookup key and cannot be inferred from a label.
	if snapshot.ServiceVersionID == uuid.Nil {
		return errors.New("service contract snapshot requires service_version_id")
	}
	// The version label is retained for diagnostics but must accompany the exact UUID pin.
	if snapshot.Version == "" {
		return errors.New("service contract snapshot requires version")
	}
	// PostgreSQL accepts only executable and refresh lifecycle states for a local snapshot.
	if snapshot.Status != "" && snapshot.Status != "active" && snapshot.Status != "stale" && snapshot.Status != "refresh_failed" {
		return errors.New("service contract snapshot status is invalid")
	}
	return nil
}

// validateServiceContractChildIdentity mirrors child-row uniqueness before a transaction can replace an existing snapshot.
func validateServiceContractChildIdentity(endpoints []fusedobject.Endpoint, webhooks []fusedobject.Webhook) error {
	endpointIDs := make(map[uuid.UUID]struct{}, len(endpoints))
	endpointNames := make(map[string]struct{}, len(endpoints))
	// One bounded pass mirrors both endpoint primary and (surface, name) selector uniqueness constraints.
	for _, endpoint := range endpoints {
		// Missing or repeated endpoint IDs cannot identify one executable row.
		if endpoint.ID == uuid.Nil || duplicateServiceContractUUID(endpointIDs, endpoint.ID) {
			return fmt.Errorf("service contract endpoint %q has an invalid or duplicate id", endpoint.Name)
		}
		surfaceKey := EndpointOperationSurface(endpoint) + ":" + endpoint.Name
		// Operation names are immutable runtime selectors and must remain unique within each surface on a version.
		if endpoint.Name == "" || duplicateServiceContractName(endpointNames, surfaceKey) {
			return fmt.Errorf("service contract endpoint name %q is duplicated", endpoint.Name)
		}
	}
	return validateServiceContractWebhookIdentity(webhooks)
}

// validateServiceContractWebhookIdentity enforces the webhook child-table keys without mixing them with endpoint selectors.
func validateServiceContractWebhookIdentity(webhooks []fusedobject.Webhook) error {
	webhookIDs := make(map[uuid.UUID]struct{}, len(webhooks))
	webhookNames := make(map[string]struct{}, len(webhooks))
	// One bounded pass mirrors both webhook primary and selector uniqueness constraints.
	for _, webhook := range webhooks {
		// Missing or repeated webhook IDs cannot identify one inbound contract row.
		if webhook.ID == uuid.Nil || duplicateServiceContractUUID(webhookIDs, webhook.ID) {
			return fmt.Errorf("service contract webhook %q has an invalid or duplicate id", webhook.Name)
		}
		// Webhook names remain exact SDK and MCP selection keys within one version.
		if duplicateServiceContractName(webhookNames, webhook.Name) {
			return fmt.Errorf("service contract webhook name %q is duplicated", webhook.Name)
		}
	}
	return nil
}

// duplicateServiceContractUUID records one UUID and reports whether the same local row key was already admitted.
func duplicateServiceContractUUID(seen map[uuid.UUID]struct{}, value uuid.UUID) bool {
	_, exists := seen[value]
	// Only first occurrence becomes the authoritative child identity.
	if !exists {
		seen[value] = struct{}{}
	}
	return exists
}

// duplicateServiceContractName records one exact selector and reports whether it would violate child-row uniqueness.
func duplicateServiceContractName(seen map[string]struct{}, value string) bool {
	_, exists := seen[value]
	// Exact selector spelling is persisted, so only exact duplicates conflict here.
	if !exists {
		seen[value] = struct{}{}
	}
	return exists
}

// prepareServiceContractEndpointRows serializes once before batching so query
// count scales with bounded batches rather than operation cardinality.
func prepareServiceContractEndpointRows(endpoints []fusedobject.Endpoint) ([]serviceContractEndpointRow, error) {
	rows := make([]serviceContractEndpointRow, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if endpoint.ID == uuid.Nil {
			return nil, fmt.Errorf("replace service contract endpoints: endpoint %q has no id", endpoint.Name)
		}
		payload, err := json.Marshal(endpoint)
		if err != nil {
			return nil, fmt.Errorf("replace service contract endpoints: marshal %s: %w", endpoint.Name, err)
		}
		// Persist NULL instead of an empty string so the partial stable_key index stays sparse.
		var stableKey *string
		if trimmed := strings.TrimSpace(endpoint.StableKey); trimmed != "" {
			stableKey = &trimmed
		}
		rows = append(rows, serviceContractEndpointRow{
			EndpointID: endpoint.ID, Surface: EndpointOperationSurface(endpoint), Name: endpoint.Name, Method: endpoint.Method,
			Path: endpoint.Path, NormalizedPath: endpoint.NormalizedPath, StableKey: stableKey, OperationJSON: payload,
		})
	}
	return rows, nil
}

// prepareServiceContractWebhookRows mirrors endpoint preparation to keep the
// transactional batch formula independent of webhook cardinality.
func prepareServiceContractWebhookRows(webhooks []fusedobject.Webhook) ([]serviceContractWebhookRow, error) {
	rows := make([]serviceContractWebhookRow, 0, len(webhooks))
	for _, webhook := range webhooks {
		if webhook.ID == uuid.Nil {
			return nil, fmt.Errorf("replace service contract webhooks: webhook %q has no id", webhook.Name)
		}
		payload, err := json.Marshal(webhook)
		if err != nil {
			return nil, fmt.Errorf("replace service contract webhooks: marshal %s: %w", webhook.Name, err)
		}
		rows = append(rows, serviceContractWebhookRow{
			WebhookID: webhook.ID, Name: webhook.Name, Method: webhook.Method, WebhookJSON: payload,
		})
	}
	return rows, nil
}

// replaceServiceContractRows clears an existing snapshot child table and inserts
// replacement rows in bounded JSONB batches inside the caller's transaction.
func replaceServiceContractRows[T any](
	ctx context.Context,
	tx pgx.Tx,
	snapshotID uuid.UUID,
	label, deleteSQL, insertSQL string,
	rows []T,
) error {
	// Clear prior child rows before inserting the replacement contract snapshot.
	if _, err := tx.Exec(ctx, deleteSQL, snapshotID); err != nil {
		return fmt.Errorf("replace %s: delete: %w", label, err)
	}
	return writeServiceContractBatches(rows, func(payload []byte) error {
		// Fail the transaction if any bounded JSONB batch insert fails.
		if _, err := tx.Exec(ctx, insertSQL, snapshotID, payload); err != nil {
			return fmt.Errorf("replace %s: insert batch: %w", label, err)
		}
		return nil
	})
}

// replaceServiceContractEndpoints replaces all endpoint rows for a service contract snapshot.
func replaceServiceContractEndpoints(ctx context.Context, tx pgx.Tx, snapshotID uuid.UUID, rows []serviceContractEndpointRow) error {
	return replaceServiceContractRows(
		ctx,
		tx,
		snapshotID,
		"service contract endpoints",
		`DELETE FROM fused_service_contract_endpoints WHERE snapshot_id = $1`,
		`
			INSERT INTO fused_service_contract_endpoints (
				snapshot_id, endpoint_id, surface, name, method, path, normalized_path, stable_key, operation_json
			)
			SELECT $1, records.endpoint_id, COALESCE(records.surface, ''), records.name, records.method,
			       records.path, records.normalized_path, records.stable_key, records.operation_json
			FROM jsonb_to_recordset($2::jsonb) AS records(
				endpoint_id uuid, surface text, name text, method text, path text,
				normalized_path text, stable_key text, operation_json jsonb
			)`,
		rows,
	)
}

// replaceServiceContractWebhooks replaces all webhook rows for a service contract snapshot.
func replaceServiceContractWebhooks(ctx context.Context, tx pgx.Tx, snapshotID uuid.UUID, rows []serviceContractWebhookRow) error {
	return replaceServiceContractRows(
		ctx,
		tx,
		snapshotID,
		"service contract webhooks",
		`DELETE FROM fused_service_contract_webhooks WHERE snapshot_id = $1`,
		`
			INSERT INTO fused_service_contract_webhooks (
				snapshot_id, webhook_id, name, method, webhook_json
			)
			SELECT $1, records.webhook_id, records.name, records.method, records.webhook_json
			FROM jsonb_to_recordset($2::jsonb) AS records(
				webhook_id uuid, name text, method text, webhook_json jsonb
			)`,
		rows,
	)
}

func writeServiceContractBatches[T any](rows []T, write func([]byte) error) error {
	for start := 0; start < len(rows); start += serviceContractSnapshotWriteBatchSize {
		// Row-bounded batches prevent unusually large contracts from turning a
		// single statement into an unbounded PostgreSQL protocol payload.
		payload, err := json.Marshal(rows[start:min(start+serviceContractSnapshotWriteBatchSize, len(rows))])
		if err != nil {
			return fmt.Errorf("marshal service contract write batch: %w", err)
		}
		if err := write(payload); err != nil {
			return err
		}
	}
	return nil
}

// queryValidatedServiceContractPayload loads a snapshot's execution envelope
// and JSONB payload, rejecting missing snapshots and incompatible contracts
// before callers decode the payload.
func (s *postgresStore) queryValidatedServiceContractPayload(
	ctx context.Context,
	query string,
	args ...any,
) (fusedobject.ExecutionContractEnvelope, []byte, error) {
	var envelope fusedobject.ExecutionContractEnvelope
	var payload []byte
	err := s.db.QueryRow(ctx, query, args...).Scan(&envelope.ContractVersion, &envelope.RequiredCapabilities, &payload)
	// Missing snapshots are recoverable only through explicit activation, never a mutable Registry fallback.
	if errors.Is(err, pgx.ErrNoRows) {
		return fusedobject.ExecutionContractEnvelope{}, nil, ErrServiceContractSnapshotNotFound
	}
	// Database errors remain distinct from an authoritative missing snapshot.
	if err != nil {
		return fusedobject.ExecutionContractEnvelope{}, nil, err
	}
	// Stored capability declarations must validate before decoding executable contract payloads.
	if err := validatePersistedExecutionContract(envelope); err != nil {
		return fusedobject.ExecutionContractEnvelope{}, nil, err
	}
	return envelope, payload, nil
}

// GetServiceContractMetadata validates one exact local snapshot before its immutable dictionary enters the runtime cache.
func (s *postgresStore) GetServiceContractMetadata(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (*fusedobject.ServiceMetadata, error) {
	envelope, payload, err := s.queryValidatedServiceContractPayload(ctx, `
		SELECT contract_version, required_capabilities, service_metadata
		FROM fused_service_contract_snapshots
		WHERE service_id = $1 AND service_version_id = $2`,
		serviceID, serviceVersionID,
	)
	// Propagate snapshot lookup or contract-compatibility errors before unmarshaling.
	if err != nil {
		return nil, err
	}
	var metadata fusedobject.ServiceMetadata
	// Corrupt metadata cannot be cached with a valid-looking execution envelope.
	if err := json.Unmarshal(payload, &metadata); err != nil {
		return nil, fmt.Errorf("decode service contract metadata: %w", err)
	}
	metadata.ExecutionContractEnvelope = envelope
	// Rebuild one validated dictionary at the cache-load boundary, never once per operation query.
	if err := schemacontract.PrepareDefinitions(&metadata); err != nil {
		return nil, err
	}
	return &metadata, nil
}

// ListServiceContractMetadata resolves every exact snapshot reference through
// one SQL statement and rejects the whole batch when any snapshot is absent.
func (s *postgresStore) ListServiceContractMetadata(ctx context.Context, refs []ServiceContractMetadataRef) (map[ServiceContractMetadataRef]*fusedobject.ServiceMetadata, error) {
	result := make(map[ServiceContractMetadataRef]*fusedobject.ServiceMetadata, len(refs))
	// Empty app scopes avoid issuing a query while retaining a non-nil result.
	if len(refs) == 0 {
		return result, nil
	}
	serviceIDs, versionIDs := serviceContractMetadataRefArrays(refs)
	rows, err := s.db.Query(ctx, `
		SELECT input.service_id, input.service_version_id,
		       snapshots.contract_version, snapshots.required_capabilities,
		       snapshots.service_metadata
		FROM unnest($1::uuid[], $2::uuid[]) AS input(service_id, service_version_id)
		LEFT JOIN fused_service_contract_snapshots snapshots
		  ON snapshots.service_id = input.service_id
		 AND snapshots.service_version_id = input.service_version_id`, serviceIDs, versionIDs)
	// Query failures remain distinguishable from missing exact snapshots.
	if err != nil {
		return nil, fmt.Errorf("list service contract metadata: query: %w", err)
	}
	defer rows.Close()
	return collectServiceContractMetadata(rows, result)
}

// serviceContractMetadataRefArrays prepares parallel typed arrays for the
// PostgreSQL set input without serializing application scope into ad hoc SQL.
func serviceContractMetadataRefArrays(refs []ServiceContractMetadataRef) ([]uuid.UUID, []uuid.UUID) {
	serviceIDs := make([]uuid.UUID, len(refs))
	versionIDs := make([]uuid.UUID, len(refs))
	for index, ref := range refs {
		serviceIDs[index], versionIDs[index] = ref.ServiceID, ref.ServiceVersionID
	}
	return serviceIDs, versionIDs
}

// serviceContractMetadataRows captures the pgx row surface needed by the
// collector and keeps decoding independently testable.
type serviceContractMetadataRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

// collectServiceContractMetadata validates each persisted execution envelope
// before admitting metadata to the runtime cache.
func collectServiceContractMetadata(rows serviceContractMetadataRows, result map[ServiceContractMetadataRef]*fusedobject.ServiceMetadata) (map[ServiceContractMetadataRef]*fusedobject.ServiceMetadata, error) {
	for rows.Next() {
		var ref ServiceContractMetadataRef
		var contractVersion *int
		var requiredCapabilities []string
		var payload []byte
		// Scan errors abort the whole batch because partial runtime metadata must
		// never be admitted to the cache.
		if err := rows.Scan(&ref.ServiceID, &ref.ServiceVersionID, &contractVersion, &requiredCapabilities, &payload); err != nil {
			return nil, err
		}
		// A missing joined row means the requested immutable runtime contract was
		// never applied locally, so the app cannot safely start from a partial set.
		if contractVersion == nil || payload == nil {
			return nil, ErrServiceContractSnapshotNotFound
		}
		envelope := fusedobject.ExecutionContractEnvelope{ContractVersion: *contractVersion, RequiredCapabilities: requiredCapabilities}
		// Compatibility validation runs before JSON decoding so unsupported
		// execution semantics fail closed at the local contract boundary.
		if err := validatePersistedExecutionContract(envelope); err != nil {
			return nil, err
		}
		var metadata fusedobject.ServiceMetadata
		// Malformed persisted JSON invalidates the complete cold-cache batch.
		if err := json.Unmarshal(payload, &metadata); err != nil {
			return nil, fmt.Errorf("decode service contract metadata: %w", err)
		}
		metadata.ExecutionContractEnvelope = envelope
		// Each exact service version receives an isolated index before entering the shared runtime cache.
		if err := schemacontract.PrepareDefinitions(&metadata); err != nil {
			return nil, err
		}
		result[ref] = &metadata
	}
	return result, rows.Err()
}

// GetServiceContractEndpointByName loads one validated primary-surface operation definition from a local snapshot,
// falling back to an unambiguous secondary-surface match when only one surface defines endpointName.
func (s *postgresStore) GetServiceContractEndpointByName(ctx context.Context, serviceID, serviceVersionID uuid.UUID, endpointName string) (*fusedobject.Endpoint, error) {
	ep, err := s.GetServiceContractEndpointBySurfaceAndName(ctx, serviceID, serviceVersionID, "", endpointName)
	// Return primary-surface matches and real storage/snapshot errors immediately.
	if err == nil || !errors.Is(err, ErrServiceContractEndpointNotFound) {
		return ep, err
	}
	_, payload, fallbackErr := s.queryValidatedServiceContractPayload(ctx, `
		SELECT snapshots.contract_version, snapshots.required_capabilities,
		       (SELECT endpoints.operation_json
		        FROM fused_service_contract_endpoints endpoints
		        WHERE endpoints.snapshot_id = snapshots.id
		          AND endpoints.name = $3
		        ORDER BY endpoints.surface ASC
		        LIMIT 1)
		FROM fused_service_contract_snapshots snapshots
		WHERE snapshots.service_id = $1
		  AND snapshots.service_version_id = $2`,
		serviceID, serviceVersionID, endpointName,
	)
	// Propagate snapshot lookup or contract-compatibility errors before inspecting the fallback payload.
	if fallbackErr != nil {
		return nil, fallbackErr
	}
	// Return ErrServiceContractEndpointNotFound when no surface defines endpointName.
	if payload == nil {
		return nil, ErrServiceContractEndpointNotFound
	}
	var endpoint fusedobject.Endpoint
	// Reject corrupted endpoint JSON before returning it to legacy callers.
	if err := json.Unmarshal(payload, &endpoint); err != nil {
		return nil, fmt.Errorf("decode service contract endpoint: %w", err)
	}
	return &endpoint, nil
}

// GetServiceContractEndpointBySurfaceAndName loads one validated operation definition scoped strictly to surface ("", "mcp", or "a2a").
func (s *postgresStore) GetServiceContractEndpointBySurfaceAndName(ctx context.Context, serviceID, serviceVersionID uuid.UUID, surface, endpointName string) (*fusedobject.Endpoint, error) {
	normSurface := strings.ToLower(strings.TrimSpace(surface))
	_, payload, err := s.queryValidatedServiceContractPayload(ctx, `
		SELECT snapshots.contract_version, snapshots.required_capabilities, endpoints.operation_json
		FROM fused_service_contract_snapshots snapshots
		LEFT JOIN fused_service_contract_endpoints endpoints
		  ON endpoints.snapshot_id = snapshots.id
		 AND endpoints.surface = $3
		 AND endpoints.name = $4
		WHERE snapshots.service_id = $1
		  AND snapshots.service_version_id = $2`,
		serviceID, serviceVersionID, normSurface, endpointName,
	)
	// Propagate snapshot lookup or contract-compatibility errors before inspecting the joined endpoint.
	if err != nil {
		return nil, err
	}
	// A nil left-joined operation payload distinguishes an unknown endpoint on this surface from a missing snapshot.
	if payload == nil {
		return nil, ErrServiceContractEndpointNotFound
	}
	var endpoint fusedobject.Endpoint
	// Reject corrupted endpoint JSON before returning it to the execution runtime.
	if err := json.Unmarshal(payload, &endpoint); err != nil {
		return nil, fmt.Errorf("decode service contract endpoint: %w", err)
	}
	return &endpoint, nil
}

func (s *postgresStore) ListServiceContractEndpointsByNames(ctx context.Context, serviceID, serviceVersionID uuid.UUID, endpointNames []string) ([]fusedobject.Endpoint, error) {
	snapshotID, err := s.getServiceContractSnapshotID(ctx, serviceID, serviceVersionID)
	if err != nil || len(endpointNames) == 0 {
		return nil, err
	}
	return s.listServiceContractEndpoints(ctx, `
		SELECT operation_json
		FROM fused_service_contract_endpoints
		WHERE snapshot_id = $1
		  AND name = ANY($2)
		ORDER BY name`,
		snapshotID, endpointNames,
	)
}

// ListServiceContractEndpointsForSelections returns exact service contract endpoints for selections through one app-scoped query or cache lookup.
func (s *postgresStore) ListServiceContractEndpointsForSelections(ctx context.Context, selections []ServiceContractEndpointSelection, endpointNames []string) ([]ServiceContractEndpointMatch, error) {
	if len(selections) == 0 {
		return nil, nil
	}
	payload, err := json.Marshal(selections)
	if err != nil {
		return nil, fmt.Errorf("encode service contract endpoint selections: %w", err)
	}
	rows, err := s.db.Query(ctx, `
		WITH requested AS (
			SELECT (item->>'selection_index')::integer AS selection_index,
			       (item->>'service_id')::uuid AS service_id,
			       (item->>'service_version_id')::uuid AS service_version_id,
			       COALESCE((item->>'select_all')::boolean, false) AS select_all,
			       CASE WHEN jsonb_typeof(item->'endpoint_ids') = 'array'
			            THEN item->'endpoint_ids' ELSE '[]'::jsonb END AS endpoint_ids,
			       CASE WHEN jsonb_typeof(item->'operation_names') = 'array'
			            THEN item->'operation_names' ELSE '[]'::jsonb END AS operation_names,
			       CASE WHEN jsonb_typeof(item->'endpoint_names') = 'array'
			            THEN item->'endpoint_names' ELSE '[]'::jsonb END AS endpoint_names
			FROM jsonb_array_elements($1::jsonb) AS item
		), resolved AS (
			SELECT requested.*, snapshots.id AS snapshot_id
			FROM requested
			LEFT JOIN fused_service_contract_snapshots snapshots
			  ON snapshots.service_id = requested.service_id
			 AND snapshots.service_version_id = requested.service_version_id
		)
		SELECT resolved.selection_index, resolved.snapshot_id,
		       snapshots.contract_version, snapshots.required_capabilities,
		       endpoints.operation_json
		FROM resolved
		LEFT JOIN fused_service_contract_snapshots snapshots
		  ON snapshots.id = resolved.snapshot_id
		LEFT JOIN fused_service_contract_endpoints endpoints
		  ON endpoints.snapshot_id = resolved.snapshot_id
		 AND (COALESCE(cardinality($2::text[]), 0) = 0 OR endpoints.name = ANY($2::text[]))
		 AND (
		   jsonb_array_length(resolved.endpoint_names) = 0
		   OR EXISTS (
		     SELECT 1
		     FROM jsonb_array_elements_text(resolved.endpoint_names) allowed(endpoint_name)
		     WHERE allowed.endpoint_name = endpoints.name
		   )
		 )
		 AND (
		   resolved.select_all
		   OR EXISTS (
		     SELECT 1
		     FROM jsonb_array_elements_text(resolved.endpoint_ids) allowed(endpoint_id)
		     WHERE allowed.endpoint_id::uuid = endpoints.endpoint_id
		   )
		   OR EXISTS (
		     SELECT 1
		     FROM jsonb_array_elements_text(resolved.operation_names) allowed(operation_name)
		     WHERE allowed.operation_name = endpoints.name
		   )
		 )
		ORDER BY resolved.selection_index, endpoints.name`, payload, endpointNames)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanServiceContractEndpointMatches(rows)
}

func scanServiceContractEndpointMatches(rows pgx.Rows) ([]ServiceContractEndpointMatch, error) {
	var matches []ServiceContractEndpointMatch
	for rows.Next() {
		var selectionIndex int
		var snapshotID *uuid.UUID
		var contractVersion *int
		var requiredCapabilities []string
		var operationJSON []byte
		if err := rows.Scan(&selectionIndex, &snapshotID, &contractVersion, &requiredCapabilities, &operationJSON); err != nil {
			return nil, err
		}
		if snapshotID == nil || contractVersion == nil {
			return nil, ErrServiceContractSnapshotNotFound
		}
		envelope := fusedobject.ExecutionContractEnvelope{ContractVersion: *contractVersion, RequiredCapabilities: requiredCapabilities}
		if err := validatePersistedExecutionContract(envelope); err != nil {
			return nil, err
		}
		if operationJSON == nil {
			continue
		}
		var endpoint fusedobject.Endpoint
		if err := json.Unmarshal(operationJSON, &endpoint); err != nil {
			return nil, fmt.Errorf("decode selected service contract operation: %w", err)
		}
		matches = append(matches, ServiceContractEndpointMatch{SelectionIndex: selectionIndex, Endpoint: endpoint})
	}
	return matches, rows.Err()
}

// ListServiceContractWebhooksForSelections returns selected immutable webhook contracts
// for an app scope through one set-based query.
func (s *postgresStore) ListServiceContractWebhooksForSelections(ctx context.Context, selections []ServiceContractWebhookSelection) ([]ServiceContractWebhookMatch, error) {
	if len(selections) == 0 {
		return nil, nil
	}
	payload, err := json.Marshal(selections)
	if err != nil {
		return nil, fmt.Errorf("encode service contract webhook selections: %w", err)
	}
	rows, err := s.db.Query(ctx, `
		WITH requested AS (
			SELECT (item->>'selection_index')::integer AS selection_index,
			       (item->>'service_id')::uuid AS service_id,
			       (item->>'service_version_id')::uuid AS service_version_id,
			       COALESCE((item->>'select_all')::boolean, false) AS select_all,
			       CASE WHEN jsonb_typeof(item->'webhook_ids') = 'array'
			            THEN item->'webhook_ids' ELSE '[]'::jsonb END AS webhook_ids,
			       CASE WHEN jsonb_typeof(item->'webhook_names') = 'array'
			            THEN item->'webhook_names' ELSE '[]'::jsonb END AS webhook_names
			FROM jsonb_array_elements($1::jsonb) AS item
		), resolved AS (
			SELECT requested.*, snapshots.id AS snapshot_id
			FROM requested
			LEFT JOIN fused_service_contract_snapshots snapshots
			  ON snapshots.service_id = requested.service_id
			 AND snapshots.service_version_id = requested.service_version_id
		)
		SELECT resolved.selection_index,
		       COALESCE(snapshots.service_metadata->>'name', '') AS service_name,
		       webhooks.webhook_json
		FROM resolved
		JOIN fused_service_contract_snapshots snapshots
		  ON snapshots.id = resolved.snapshot_id
		JOIN fused_service_contract_webhooks webhooks
		  ON webhooks.snapshot_id = resolved.snapshot_id
		 AND (
		   resolved.select_all
		   OR EXISTS (
		     SELECT 1
		     FROM jsonb_array_elements_text(resolved.webhook_ids) allowed(webhook_id)
		     WHERE allowed.webhook_id::uuid = webhooks.webhook_id
		   )
		   OR EXISTS (
		     SELECT 1
		     FROM jsonb_array_elements_text(resolved.webhook_names) allowed(webhook_name)
		     WHERE allowed.webhook_name = webhooks.name
		   )
		 )
		ORDER BY resolved.selection_index, webhooks.name`, payload)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanServiceContractWebhookMatches(rows)
}

func scanServiceContractWebhookMatches(rows pgx.Rows) ([]ServiceContractWebhookMatch, error) {
	var matches []ServiceContractWebhookMatch
	for rows.Next() {
		var selectionIndex int
		var serviceName string
		var webhookJSON []byte
		if err := rows.Scan(&selectionIndex, &serviceName, &webhookJSON); err != nil {
			return nil, err
		}
		if len(webhookJSON) == 0 {
			continue
		}
		var webhook fusedobject.Webhook
		if err := json.Unmarshal(webhookJSON, &webhook); err != nil {
			return nil, fmt.Errorf("decode selected service contract webhook: %w", err)
		}
		matches = append(matches, ServiceContractWebhookMatch{
			SelectionIndex: selectionIndex,
			ServiceName:    strings.TrimSpace(serviceName),
			Webhook:        webhook,
		})
	}
	return matches, rows.Err()
}

func (s *postgresStore) ListServiceContractEndpointsByIDs(ctx context.Context, serviceID, serviceVersionID uuid.UUID, endpointIDs []uuid.UUID) ([]fusedobject.Endpoint, error) {
	snapshotID, err := s.getServiceContractSnapshotID(ctx, serviceID, serviceVersionID)
	if err != nil || len(endpointIDs) == 0 {
		return nil, err
	}
	return s.listServiceContractEndpoints(ctx, `
		SELECT operation_json
		FROM fused_service_contract_endpoints
		WHERE snapshot_id = $1
		  AND endpoint_id = ANY($2)
		ORDER BY name`,
		snapshotID, endpointIDs,
	)
}

func (s *postgresStore) ListServiceContractOperations(ctx context.Context, serviceID, serviceVersionID uuid.UUID) ([]fusedobject.Endpoint, error) {
	snapshotID, err := s.getServiceContractSnapshotID(ctx, serviceID, serviceVersionID)
	if err != nil {
		return nil, err
	}
	return s.listServiceContractEndpoints(ctx, `
		SELECT operation_json
		FROM fused_service_contract_endpoints
		WHERE snapshot_id = $1
		ORDER BY name`,
		snapshotID,
	)
}

func (s *postgresStore) getServiceContractSnapshotID(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (uuid.UUID, error) {
	var snapshotID uuid.UUID
	var envelope fusedobject.ExecutionContractEnvelope
	err := s.db.QueryRow(ctx, `
		SELECT id, contract_version, required_capabilities
		FROM fused_service_contract_snapshots
		WHERE service_id = $1 AND service_version_id = $2`,
		serviceID, serviceVersionID,
	).Scan(&snapshotID, &envelope.ContractVersion, &envelope.RequiredCapabilities)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrServiceContractSnapshotNotFound
	}
	if err != nil {
		return uuid.Nil, err
	}
	if err := validatePersistedExecutionContract(envelope); err != nil {
		return uuid.Nil, err
	}
	return snapshotID, nil
}

func validatePersistedExecutionContract(envelope fusedobject.ExecutionContractEnvelope) error {
	if err := fusedobject.ValidateExecutionContractEnvelope(envelope); err != nil {
		return fmt.Errorf("persisted service contract: %w", err)
	}
	return nil
}

func (s *postgresStore) listServiceContractEndpoints(ctx context.Context, query string, args ...any) ([]fusedobject.Endpoint, error) {
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fusedobject.Endpoint
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var endpoint fusedobject.Endpoint
		if err := json.Unmarshal(payload, &endpoint); err != nil {
			return nil, fmt.Errorf("decode service contract operation: %w", err)
		}
		out = append(out, endpoint)
	}
	return out, rows.Err()
}

// WebhookEventCatalogChecker verifies whether a candidate event name is declared on a service version's contract snapshot.
type WebhookEventCatalogChecker interface {
	HasServiceContractWebhookEvent(ctx context.Context, serviceID, serviceVersionID uuid.UUID, eventName string) (bool, error)
}

// HasServiceContractWebhookEvent checks whether eventName exists in the service version's contract webhook catalog.
func (s *postgresStore) HasServiceContractWebhookEvent(ctx context.Context, serviceID, serviceVersionID uuid.UUID, eventName string) (bool, error) {
	// Reject incomplete scope or blank candidate names before querying PostgreSQL.
	if serviceID == uuid.Nil || serviceVersionID == uuid.Nil || strings.TrimSpace(eventName) == "" {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM fused_service_contract_snapshots snapshot
			JOIN fused_service_contract_webhooks webhook ON webhook.snapshot_id = snapshot.id
			WHERE snapshot.service_id = $1
			  AND snapshot.service_version_id = $2
			  AND webhook.name = $3
		)`,
		serviceID, serviceVersionID, eventName,
	).Scan(&exists)
	// Propagate storage errors so callers fail closed instead of accepting unverified names.
	if err != nil {
		return false, fmt.Errorf("HasServiceContractWebhookEvent: %w", err)
	}
	return exists, nil
}

// HasServiceContractWebhookEvent delegates catalog membership checks to the backing store without caching unverified lookups.
func (s *cachedStore) HasServiceContractWebhookEvent(ctx context.Context, serviceID, serviceVersionID uuid.UUID, eventName string) (bool, error) {
	checker, ok := s.Store.(WebhookEventCatalogChecker)
	// Stores without contract catalog lookup must fail closed to UNKNOWN.
	if !ok {
		return false, nil
	}
	return checker.HasServiceContractWebhookEvent(ctx, serviceID, serviceVersionID, eventName)
}

// ServiceContractWebhookAvailabilityChecker reports whether a service version's contract snapshot exists and declares any webhook events.
type ServiceContractWebhookAvailabilityChecker interface {
	ServiceContractWebhookAvailability(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (snapshotPresent bool, hasWebhooks bool, err error)
}

// ServiceContractWebhookAvailability checks whether the service version has a persisted contract snapshot and at least one declared webhook event.
func (s *postgresStore) ServiceContractWebhookAvailability(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (bool, bool, error) {
	// Missing service or version identity cannot match a persisted contract snapshot.
	if serviceID == uuid.Nil || serviceVersionID == uuid.Nil {
		return false, false, nil
	}
	var snapshotPresent, hasWebhooks bool
	err := s.db.QueryRow(ctx, `
		SELECT
			EXISTS (
				SELECT 1
				FROM fused_service_contract_snapshots
				WHERE service_id = $1 AND service_version_id = $2
			),
			EXISTS (
				SELECT 1
				FROM fused_service_contract_snapshots snapshot
				JOIN fused_service_contract_webhooks webhook ON webhook.snapshot_id = snapshot.id
				WHERE snapshot.service_id = $1 AND snapshot.service_version_id = $2
			)`,
		serviceID, serviceVersionID,
	).Scan(&snapshotPresent, &hasWebhooks)
	// Surface storage failures explicitly so webhook planning does not silently bypass validation.
	if err != nil {
		return false, false, fmt.Errorf("ServiceContractWebhookAvailability: %w", err)
	}
	return snapshotPresent, hasWebhooks, nil
}

// ServiceContractWebhookAvailability delegates contract webhook availability lookups to the backing store.
func (s *cachedStore) ServiceContractWebhookAvailability(ctx context.Context, serviceID, serviceVersionID uuid.UUID) (bool, bool, error) {
	checker, ok := s.Store.(ServiceContractWebhookAvailabilityChecker)
	// Legacy test adapters without contract snapshot storage report no snapshot present.
	if !ok {
		return false, false, nil
	}
	return checker.ServiceContractWebhookAvailability(ctx, serviceID, serviceVersionID)
}

func serviceContractHash(snapshot ServiceContractSnapshot) (string, error) {
	stable := serviceContractHashInput{
		ContractVersion:      snapshot.ContractVersion,
		RequiredCapabilities: append([]string{}, snapshot.RequiredCapabilities...),
		ServiceMetadata:      snapshot.ServiceMetadata,
		Endpoints:            append([]fusedobject.Endpoint(nil), snapshot.Endpoints...),
		Webhooks:             append([]fusedobject.Webhook(nil), snapshot.Webhooks...),
	}
	sort.Strings(stable.RequiredCapabilities)
	sort.Slice(stable.Endpoints, func(i, j int) bool {
		return stable.Endpoints[i].ID.String() < stable.Endpoints[j].ID.String()
	})
	sort.Slice(stable.Webhooks, func(i, j int) bool {
		return stable.Webhooks[i].ID.String() < stable.Webhooks[j].ID.String()
	})
	stable, err := normalizeServiceContractHashInput(stable)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(stable)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}
