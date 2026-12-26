package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/singleflight"

	"github.com/Usefused/engine/internal/engine/managedauthclient"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
)

const (
	appTokensRoute                    = "/app-tokens"
	workspaceServiceActivationTimeout = 45 * time.Second
)

// ServiceVerifier is the Registry-lookup capability workspace membership
// writes need: confirm a service ID is real and resolve version tags to exact
// API-version IDs before Engine persists a workspace service version.
// Defined here as a small interface (not sandbox.RegistryClient's full one) so
// this package only depends on the methods it actually uses --
// *sandbox.HTTPRegistryClient satisfies this without sandbox.RegistryClient
// needing to declare it, so none of that interface's existing mocks (used
// throughout the sandbox package's own tests) need updating for this.
// FetchServiceMetadata is already part of sandbox.RegistryClient (used at SDK
// connect), so pulling it in here doesn't grow the concrete client's surface
// -- it lets webhook registration apply (upsertWorkspaceServiceWebhooks,
// workspace_config_handlers.go) fetch a service's IncomingWebhookConfig once
// per apply, instead of the ingress path fetching it once per request.
type ServiceVerifier interface {
	VerifyServiceExists(ctx context.Context, serviceID uuid.UUID, apiKey string) (string, string, string, uuid.UUID, error)
	FetchServiceVersionRevisions(ctx context.Context, refs []sandbox.ServiceVersionRef, apiKey string) ([]sandbox.ServiceVersionRevision, error)
	FetchServiceVersionAuthConfigs(ctx context.Context, refs []sandbox.ServiceVersionRef, apiKey string) ([]sandbox.ServiceVersionAuthConfigs, error)
	FetchLatestServiceVersions(ctx context.Context, serviceIDs []uuid.UUID, apiKey string) ([]sandbox.ServiceVersionResolvedRef, error)
	FetchServiceMetadata(ctx context.Context, serviceID uuid.UUID, version string) (*fusedobject.ServiceMetadata, error)
}

// WorkspaceHandler returns an http.Handler for the /workspace subtree.
// It is mounted at /workspace in main.go and handles Engine-local workspace
// membership — it is NOT a proxy to the Registry.
//
// Workspace membership lives in the Engine's own DB. Proxying it to the Registry would
// serve stale or wrong data; the Engine is the authoritative source here.
func WorkspaceHandler(s store.Store, verifier ServiceVerifier, masterKey []byte, tokenRevoker AppTokenRevoker, managedConnect *managedauthclient.ConnectClient, redirectURIs ...string) http.Handler {
	return WorkspaceHandlerWithOptions(s, verifier, masterKey, tokenRevoker, managedConnect, redirectURIs, nil)
}

// WorkspaceHandlerWithOptions mounts the /workspace subtree with optional callback hooks
// while preserving the existing WorkspaceHandler signature for callers and tests.
func WorkspaceHandlerWithOptions(s store.Store, verifier ServiceVerifier, masterKey []byte, tokenRevoker AppTokenRevoker, managedConnect *managedauthclient.ConnectClient, redirectURIs []string, callbackOpts []ConnectCallbackOption) http.Handler {
	r := chi.NewRouter()
	redirectURI := firstRedirectURI(redirectURIs)
	r.Post("/services", addServiceHandler(s, verifier))
	// Private webhook bodies stay under the authenticated workspace control namespace and exact receipt scope.
	r.Get("/services/{service_id}/webhooks/{registration_id}/receipts/{event_id}/diagnostics", WebhookDiagnosticsHandler(s, masterKey))
	// Imported catalogs remain private; mutations additionally require authoritative service ownership.
	ownership, _ := verifier.(ServiceVisibilityResolver)
	catalogFetcher, _ := verifier.(registryMCPCatalogFetcher)
	r.Get("/services/{id}/versions/{version_id}/mcp-catalog", GetMCPCatalogHandlerWithRegistry(s, catalogFetcher))
	r.Post("/services/{id}/versions/{version_id}/mcp-catalog/discover", DiscoverMCPCatalogHandler(s, masterKey, ownership))
	r.Post("/services/{id}/versions/{version_id}/mcp-catalog/apply", ApplyMCPCatalogHandler(s, ownership))
	r.Post("/services/{id}/versions/{version_id}/refresh", RefreshServiceContractHandler(s, runtimeContractFetcher(verifier)))
	r.Delete("/services/{id}", removeServiceHandler(s))

	r.Post("/buckets", CreateBucketHandler(s))
	r.Delete("/buckets/{name}", DeleteBucketHandler(s))
	r.Get("/connect-branding", GetConnectBrandingHandler(s))
	r.Put("/connect-branding", UpsertConnectBrandingHandler(s))

	r.Put("/buckets/{id}/values", UpsertBucketValueHandler(s))
	r.Delete("/buckets/{id}/values", DeleteBucketValueHandler(s))
	// Generic secrets are bucket-scoped by the route and never infer a provider service.
	r.Put("/buckets/{id}/secrets", UpsertBucketSecretHandler(s, masterKey))
	// Retrieval uses POST for browser CSRF protection and a separate reveal grant.
	r.Post("/buckets/{bucket_id}/secrets/{secret_id}/reveal", RevealBucketSecretHandler(s, masterKey))
	r.Put("/buckets/{bucket_id}/secrets/{secret_id}/exportable", SetBucketSecretExportableHandler(s))

	r.Post("/buckets/{bucket_id}/services/{service_id}/connect/sessions", StartConnectSessionHandler(s, verifier, masterKey, managedConnect, redirectURI))
	// These token-authenticated browser routes stay beside the provider callback
	// because they are runtime handoffs, not control-plane form mutations.
	r.Get("/connect/input", ConnectInputPageHandler(s, verifier, masterKey, managedConnect, redirectURI))
	r.Post("/connect/input", ConnectInputSubmitHandler(s, verifier, masterKey, managedConnect, redirectURI))
	r.Delete("/buckets/{bucket_id}/auth/connections/{connection_id}", DeleteAuthConnectionHandler(s))
	// Callback exchange uses the URI pinned in the session, never mutable process configuration.
	r.Get("/connect/callback", ConnectCallbackHandler(s, verifier, masterKey, managedConnect, callbackOpts...))

	r.Put("/secrets", UpsertSecretHandler(s, masterKey))
	r.Put("/secrets/bulk", UpsertSecretsHandler(s, masterKey))
	r.Delete("/secrets", DeleteSecretHandler(s))

	r.Post(appTokensRoute, GenerateAppTokenHandler(s))
	r.Post(appTokensRoute+"/rotate", RotateAppTokenHandler(s, tokenRevoker))
	r.Delete(appTokensRoute, RevokeAppTokenHandler(tokenRevoker))

	return r
}

func runtimeContractFetcher(verifier ServiceVerifier) RuntimeContractFetcher {
	fetcher, _ := verifier.(RuntimeContractFetcher)
	return fetcher
}

// addServiceRequest is the JSON body for POST /workspace/services.
type addServiceRequest struct {
	ServiceID        string `json:"service_id"`
	ServiceName      string `json:"service_name"`
	VersionTag       string `json:"version_tag"`
	ServiceVersionID string `json:"service_version_id"`
}

// parseAddServiceRequest decodes and validates the request body, returning
// the parsed service ID alongside the raw request. Split out from
// addServiceHandler so that function's branching stays focused on the
// verify-then-write flow, not body parsing.
func parseAddServiceRequest(r *http.Request) (addServiceRequest, uuid.UUID, error) {
	var req addServiceRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return req, uuid.Nil, errors.New("invalid request body")
	}
	if req.ServiceID == "" {
		return req, uuid.Nil, errors.New("service_id is required")
	}
	svcID, err := uuid.Parse(req.ServiceID)
	if err != nil {
		return req, uuid.Nil, errors.New("service_id must be a valid UUID")
	}
	if strings.TrimSpace(req.ServiceVersionID) != "" {
		if strings.TrimSpace(req.VersionTag) == "" {
			return req, uuid.Nil, errors.New("service_version_id requires version_tag")
		}
		if _, err := uuid.Parse(strings.TrimSpace(req.ServiceVersionID)); err != nil {
			return req, uuid.Nil, errors.New("service_version_id must be a valid UUID")
		}
	}
	return req, svcID, nil
}

// addServiceHandler handles POST /workspace/services.
// It validates the caller's API key, resolves their workspace, verifies the
// service against the Registry, then writes a workspace service version. An OTEL span
// is emitted because this is a workspace-wide admin action that requires an
// audit trail (compliance requirement) -- covering the verification step too,
// not just the write, so a blocked "add nonexistent/unauthorized service"
// attempt shows up in the audit trail rather than only successful writes.
func addServiceHandler(s store.Store, verifier ServiceVerifier) http.HandlerFunc {
	return addServiceHandlerWithTimeout(s, verifier, workspaceServiceActivationTimeout)
}

// addServiceHandlerWithTimeout owns duplicate suppression and an injectable end-to-end activation budget.
func addServiceHandlerWithTimeout(s store.Store, verifier ServiceVerifier, timeout time.Duration) http.HandlerFunc {
	var activations singleflight.Group
	return func(w http.ResponseWriter, r *http.Request) {
		// The activation budget ends blocked Registry or PostgreSQL work before the HTTP server's write deadline.
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		ctx, span := otel.Tracer("engine").Start(ctx, "engine.workspace.add_service")
		defer span.End()
		span.SetAttributes(attribute.String("user_action", "workspace.add_service"), attribute.String("outcome", "failed"))

		apiKey := r.Header.Get("X-API-Key")
		accountID, err := controlActorAccount(ctx)
		// Authentication rejection remains observable before any service input is trusted.
		if err != nil {
			writeWorkspaceConfigError(w, workspaceConfigHTTPError{
				status: http.StatusUnauthorized, code: "authentication_required", message: "A valid Engine credential is required to add a workspace service.",
				remediation: "Log in or provide a valid Fused credential.", phase: "request_admission", commitState: "not_committed",
			}, ctx)
			return
		}
		span.SetAttributes(attribute.String("account_id", accountID.String()))

		req, svcID, err := parseAddServiceRequest(r)
		// Invalid service identity cannot reach Registry verification or local storage.
		if err != nil {
			writeWorkspaceConfigError(w, workspaceConfigHTTPError{
				status: http.StatusBadRequest, code: "invalid_workspace_service_request", message: err.Error(),
				remediation: "Provide a valid service_id and optional exact version identity.", phase: "request_admission", commitState: "not_committed",
			}, ctx)
			return
		}
		span.SetAttributes(attribute.String("service_id", svcID.String()))

		// Workspace resolution keeps the mutation on the authenticated tenant.
		if err := verifyWorkspaceActor(ctx, accountID); err != nil {
			slog.ErrorContext(ctx, "addServiceHandler: workspace not found for account", slog.Any("error", err))
			writeWorkspaceConfigError(w, workspaceConfigHTTPError{
				status: http.StatusInternalServerError, code: "workspace_resolution_failed", message: "The Engine could not resolve the workspace for service activation.",
				remediation: "Retry and check Engine logs if the problem continues.", phase: "workspace_resolution", commitState: "not_committed",
			}, ctx)
			return
		}

		call := addServiceCall{
			accountID: accountID, serviceID: svcID, apiKey: apiKey,
			version: strings.TrimSpace(req.VersionTag), versionID: parseOptionalUUID(req.ServiceVersionID),
		}
		// Identical button retries share one contract snapshot transaction instead of contending on the same PostgreSQL rows.
		_, activationErr, shared := activations.Do(workspaceServiceActivationKey(call), func() (interface{}, error) {
			return nil, verifyAndActivateService(ctx, s, verifier, call)
		})
		span.SetAttributes(attribute.Bool("activation.shared", shared))
		// Every waiter receives the same authoritative activation result.
		if activationErr != nil {
			writeAddServiceError(w, ctx, activationErr)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
}

// workspaceServiceActivationKey scopes duplicate suppression to one tenant and requested immutable version.
func workspaceServiceActivationKey(call addServiceCall) string {
	return strings.Join([]string{call.accountID.String(), call.serviceID.String(), call.version, call.versionID.String()}, ":")
}

// addServiceCall bundles verifyAndActivateService's inputs -- a plain struct
// instead of a long parameter list, since accountID/workspaceID/serviceID/
// apiKey/version all need to travel together through the verify-then-write
// flow and its span attributes.
type addServiceCall struct {
	accountID uuid.UUID
	serviceID uuid.UUID
	apiKey    string
	version   string
	versionID uuid.UUID
}

// workspaceServicePersistenceError retains the failed local phase without exposing raw database prose.
type workspaceServicePersistenceError struct {
	cause       error
	phase       string
	commitState string
}

// workspaceServiceVersionStateReader exposes the exact local idempotency check implemented by production storage.
type workspaceServiceVersionStateReader interface {
	IsWorkspaceServiceVersionActive(context.Context, uuid.UUID, uuid.UUID) (bool, error)
}

// Error preserves the underlying cause for Engine logs while public responses remain separately sanitized.
func (e *workspaceServicePersistenceError) Error() string {
	return "workspace service persistence failed during " + e.phase + ": " + e.cause.Error()
}

// Unwrap exposes only the typed cause to internal classifiers and logs.
func (e *workspaceServicePersistenceError) Unwrap() error {
	return e.cause
}

// verifyAndActivateService confirms the service is real via the Registry.
// The Registry client replaces local caller credentials with FUSED_LICENSE_KEY,
// then records the workspace service using the Registry's own name for the service
// rather than trusting whatever the client sent in the request body.
//
// Why verify at all: the client supplies service_id/service_name directly in
// the POST body, and nothing upstream of this handler confirms either is
// real -- without this, an authenticated user could add an arbitrary UUID
// with a made-up name to their own workspace. VerifyServiceExists is a slim
// GraphQL query for identity and the current version, not the full
// FetchServiceMetadata catalogue payload. Its exact version ID also avoids a
// second Registry request for ordinary service additions.
// Re-adding an active version refreshes verified identity without rewriting its immutable snapshot or pin.
func verifyAndActivateService(ctx context.Context, s store.Store, verifier ServiceVerifier, call addServiceCall) error {
	span := trace.SpanFromContext(ctx)
	ctx, sourceCell := sandbox.WithRegistrySourceOut(ctx)

	verifiedName, verifiedSlug, currentVersionTag, currentVersionID, err := verifier.VerifyServiceExists(ctx, call.serviceID, call.apiKey)
	// Registry absence and dependency failure remain distinct bounded outcomes.
	if err != nil {
		slog.WarnContext(ctx, "verifyAndActivateService: registry verification failed", slog.Any("error", err), slog.String("service_id", call.serviceID.String()))
		// Authoritative absence is caller-remediable and never reaches local persistence.
		if errors.Is(err, sandbox.ErrServiceNotFound) {
			recordWorkspaceServiceMutationFailure(span, "not_found", "workspace_service_not_found")
			return err
		}
		// Any other failure (Registry unreachable, malformed response, etc.) is
		// distinct from "service doesn't exist" -- wrap it so writeAddServiceError
		// can tell the two apart and return 502 instead of 404 for this case.
		recordWorkspaceServiceMutationFailure(span, "failed", "registry_verification_failed")
		return fmt.Errorf("%w: %w", errRegistryVerificationFailed, err)
	}

	version, serviceVersionID, err := resolveWorkspaceServiceVersionID(ctx, verifier, call.serviceID, call.apiKey, call.version, currentVersionTag, currentVersionID, call.versionID)
	// An exact version pin is required before any workspace membership write.
	if err != nil {
		recordWorkspaceServiceMutationFailure(span, "version_unavailable", "service_version_unavailable")
		return err
	}
	span.SetAttributes(attribute.String("version_tag", version), attribute.String("service_version_id", serviceVersionID.String()))
	stateReader, supportsStateRead := s.(workspaceServiceVersionStateReader)
	// Production storage avoids an expensive rewrite, while focused transitional stores may omit this optional read capability.
	if supportsStateRead {
		active, err := stateReader.IsWorkspaceServiceVersionActive(ctx, call.serviceID, serviceVersionID)
		// A failed idempotency read cannot authorize skipping snapshot materialization.
		if err != nil {
			return &workspaceServicePersistenceError{
				cause: fmt.Errorf("check workspace service version activation: %w", err),
				phase: "activation_state_check", commitState: "not_committed",
			}
		}
		// Active snapshots remain immutable, but legacy service references still need Registry-verified repair.
		if active {
			// Production storage supports metadata-only refresh; transitional stores may omit this capability.
			if writer, ok := s.(store.WorkspaceServiceIdentityWriter); ok {
				// Do not report successful repair when the canonical reference belongs to a different service.
				if err := writer.RefreshWorkspaceServiceIdentity(ctx, call.serviceID, serviceVersionID, verifiedSlug, verifiedName); err != nil {
					recordWorkspaceServiceMutationFailure(span, "failed", "workspace_service_add_failed")
					return &workspaceServicePersistenceError{cause: err, phase: "service_identity_refresh", commitState: "unknown"}
				}
			}
			span.SetAttributes(attribute.String("outcome", "already_active"))
			span.SetStatus(codes.Ok, "")
			return nil
		}
	}

	fetcher, _ := verifier.(RuntimeContractFetcher)
	// Snapshot failure prevents activation rather than admitting an unfenced runtime contract.
	if err := materializeRuntimeContractSnapshot(ctx, s, fetcher, call.accountID, call.serviceID, serviceVersionID, version, call.apiKey); err != nil {
		recordWorkspaceServiceMutationFailure(span, "contract_snapshot_failed", "contract_snapshot_failed")
		return &workspaceServicePersistenceError{cause: err, phase: "contract_snapshot_persistence", commitState: "not_committed"}
	}

	// The final local write is the only point at which activation can commit.
	if err := s.AddWorkspaceServiceVersion(ctx, call.serviceID, verifiedSlug, version, serviceVersionID, verifiedName, call.accountID); err != nil {
		recordWorkspaceServiceMutationFailure(span, "failed", "workspace_service_add_failed")
		slog.ErrorContext(ctx, "verifyAndActivateService: AddWorkspaceServiceVersion failed", slog.Any("error", err))
		return &workspaceServicePersistenceError{cause: err, phase: "workspace_membership_commit", commitState: "unknown"}
	}
	// Persist whether Local or Cloud Registry resolved this service so subsequent refreshes target the same authority.
	if regStore, ok := s.(store.WorkspaceServiceRegistryStore); ok && sourceCell.Value() != "" {
		_ = regStore.SetWorkspaceServiceRegistrySource(ctx, call.serviceID, sourceCell.Value())
	}

	span.SetAttributes(attribute.String("outcome", "success"))
	span.SetStatus(codes.Ok, "")
	return nil
}

// recordWorkspaceServiceMutationFailure sets only stable state on the existing
// workspace service span and never records Registry or store error prose.
func recordWorkspaceServiceMutationFailure(span trace.Span, outcome, code string) {
	span.SetAttributes(attribute.String("outcome", outcome), attribute.String("error.code", code))
	span.SetStatus(codes.Error, code)
}

// resolveWorkspaceServiceVersionID reuses the exact current-version identity returned by verification and looks up only other requested versions.
func resolveWorkspaceServiceVersionID(
	ctx context.Context,
	verifier ServiceVerifier,
	serviceID uuid.UUID,
	apiKey, requestedVersion, currentVersionTag string,
	currentVersionID, requestedVersionID uuid.UUID,
) (string, uuid.UUID, error) {
	version, err := resolveWorkspaceServiceVersion(requestedVersion, currentVersionTag)
	// A missing version cannot be repaired by either an ID or a second Registry lookup.
	if err != nil {
		return "", uuid.Nil, err
	}
	// A caller-pinned identity remains authoritative; contract materialization verifies the exact tuple.
	if requestedVersionID != uuid.Nil {
		return version, requestedVersionID, nil
	}
	// Verification already resolved the current immutable version, so avoid a redundant Registry round trip for ordinary UI and CLI adds.
	if currentVersionID != uuid.Nil && version == strings.TrimSpace(currentVersionTag) {
		return version, currentVersionID, nil
	}
	revision, err := fetchServiceVersionRevision(ctx, verifier, serviceID, version, apiKey)
	// Historical pins still require an exact visible-version lookup before activation.
	if err != nil {
		return "", uuid.Nil, err
	}
	return version, revision.ServiceVersionID, nil
}

func parseOptionalUUID(raw string) uuid.UUID {
	if strings.TrimSpace(raw) == "" {
		return uuid.Nil
	}
	id, _ := uuid.Parse(strings.TrimSpace(raw))
	return id
}

func resolveWorkspaceServiceVersion(requestedVersion, currentVersionTag string) (string, error) {
	if requested := strings.TrimSpace(requestedVersion); requested != "" {
		return requested, nil
	}
	if current := strings.TrimSpace(currentVersionTag); current != "" {
		return current, nil
	}
	// A workspace service with no version would make every later SDK/runtime
	// lookup float to whichever Registry version is current at execution time.
	return "", errVersionPinUnavailable
}

func fetchServiceVersionRevision(
	ctx context.Context,
	verifier ServiceVerifier,
	serviceID uuid.UUID,
	version, apiKey string,
) (sandbox.ServiceVersionRevision, error) {
	revisions, err := verifier.FetchServiceVersionRevisions(ctx, []sandbox.ServiceVersionRef{{ServiceID: serviceID, Version: version}}, apiKey)
	if err != nil {
		return sandbox.ServiceVersionRevision{}, fmt.Errorf("resolve service version %s: %w", version, err)
	}
	for _, revision := range revisions {
		if revision.ServiceID == serviceID && revision.Version == version && revision.ServiceVersionID != uuid.Nil {
			return revision, nil
		}
	}
	return sandbox.ServiceVersionRevision{}, errVersionPinUnavailable
}

// writeAddServiceError maps verifyAndActivateService's error back to an HTTP
// response. Split out from addServiceHandler to keep that function's
// branching to the request lifecycle, not error-to-status translation.
func writeAddServiceError(w http.ResponseWriter, ctx context.Context, err error) {
	databaseError, databaseUnavailable := workspaceServiceDatabaseUnavailableError(err)
	timeoutError, timedOut := workspaceServiceTimeoutError(err)
	switch {
	case timedOut:
		// Phase evidence determines whether an automatic retry is safe after the bounded cancellation.
		writeWorkspaceConfigError(w, timeoutError, ctx)
	case databaseUnavailable:
		// PostgreSQL non-writability is retryable only when activation is proven uncommitted.
		writeWorkspaceConfigError(w, databaseError, ctx)
	case errors.Is(err, sandbox.ErrServiceNotFound):
		// Registry not-found is authoritative and proves no local activation began.
		writeWorkspaceConfigError(w, workspaceConfigHTTPError{
			status: http.StatusNotFound, code: "service_not_found", message: "The selected service was not found in the Registry.",
			remediation: "Refresh the service catalogue and choose an available service.", phase: "service_verification", commitState: "not_committed",
		}, ctx)
	case errors.Is(err, errVersionPinUnavailable):
		// Missing immutable version identity stops before snapshot or membership writes.
		writeWorkspaceConfigError(w, workspaceConfigHTTPError{
			status: http.StatusConflict, code: "service_version_unavailable", message: "The service has no publishable version to pin.",
			remediation: "Publish or select a concrete service version, then retry.", phase: "service_verification", commitState: "not_committed",
		}, ctx)
	case errors.Is(err, errRegistryVerificationFailed):
		// Dependency failure occurs before local snapshot or membership mutation.
		writeWorkspaceConfigError(w, workspaceConfigHTTPError{
			status: http.StatusBadGateway, code: "registry_verification_failed", message: "The Registry could not verify the selected service.", category: "dependency", retryable: true,
			remediation: "Retry after Registry connectivity is restored.", phase: "service_verification", commitState: "not_committed",
		}, ctx)
	default:
		// Snapshot materialization can precede membership persistence, so an
		// unclassified failure cannot prove whether every local mutation committed.
		writeWorkspaceConfigError(w, workspaceConfigHTTPError{
			status: http.StatusInternalServerError, code: "workspace_service_add_failed", message: "The Engine could not add the service to this workspace.",
			remediation: "Inspect the workspace service state before retrying.", phase: "workspace_mutation", commitState: "unknown",
		}, ctx)
	}
}

// workspaceServiceTimeoutError preserves the furthest known mutation phase when the activation budget expires.
func workspaceServiceTimeoutError(err error) (workspaceConfigHTTPError, bool) {
	// Unrelated failures must continue through their more specific public classification.
	if !errors.Is(err, context.DeadlineExceeded) {
		return workspaceConfigHTTPError{}, false
	}
	phase, commitState := "workspace_mutation", "unknown"
	var persistenceError *workspaceServicePersistenceError
	// Persistence wrappers know whether membership commit had begun when cancellation won.
	if errors.As(err, &persistenceError) {
		phase, commitState = persistenceError.phase, persistenceError.commitState
	} else if errors.Is(err, errRegistryVerificationFailed) {
		// Registry verification precedes every local snapshot and membership write.
		phase, commitState = "service_verification", "not_committed"
	}
	return workspaceConfigHTTPError{
		status: http.StatusGatewayTimeout, code: "workspace_service_add_timeout",
		message: "Adding the service exceeded the Engine activation deadline.", category: "dependency", retryable: true,
		remediation: "Check whether the service is now active before retrying.", phase: phase, commitState: commitState,
	}, true
}

// workspaceServiceDatabaseUnavailableError maps PostgreSQL non-writable SQLSTATEs to a safe actionable dependency receipt.
func workspaceServiceDatabaseUnavailableError(err error) (workspaceConfigHTTPError, bool) {
	sqlState, unavailable := db.IsDatabaseUnavailable(err)
	// Explicit read-only and shutdown/restart states prove that workspace persistence is temporarily unavailable.
	if !unavailable {
		return workspaceConfigHTTPError{}, false
	}
	phase, commitState := "workspace_mutation", "unknown"
	var persistenceError *workspaceServicePersistenceError
	// Persistence phase evidence distinguishes a safe pre-membership retry from an ambiguous commit response.
	if errors.As(err, &persistenceError) {
		phase, commitState = persistenceError.phase, persistenceError.commitState
	}
	return workspaceConfigHTTPError{
		status: http.StatusServiceUnavailable, code: "workspace_database_unavailable",
		message: "The Engine database was not writable for workspace activation.", category: "dependency", retryable: true,
		details:     map[string]any{"sqlstate": sqlState, "server_detail": "PostgreSQL is read-only, shutting down, restarting, or not ready to accept this activation."},
		remediation: "Wait for the Engine database to become healthy, then check whether the service is active before retrying.",
		phase:       phase, commitState: commitState,
	}, true
}

// errRegistryVerificationFailed is never returned directly -- it exists so
// writeAddServiceError's switch has a named case to fall through to for
// "verification failed but not because the service doesn't exist" (network
// errors, malformed Registry responses, etc.), matched below.
var errRegistryVerificationFailed = errors.New("registry verification failed")

var errVersionPinUnavailable = errors.New("version pin unavailable")

// fetchServiceCardMetadataForListing batch-resolves every listed service's
// Registry-owned description, provider, visibility, and slug in one round trip,
// mirroring the visibility lookups workspace_config_handlers.go already does
// for plan/apply, rather than caching it locally: ServiceName is a one-time
// snapshot taken at add-time (upsertWorkspaceService) and can't answer "what's
// this service's slug today" for rows added before this field existed, so
// it's resolved fresh here instead of adding a column that would need its own
// backfill. A Registry failure degrades to locally persisted identity rather
// than failing a workspace list that has historically remained available
// without Registry connectivity.
func fetchServiceCardMetadataForListing(ctx context.Context, verifier ServiceVerifier, apiKey string, serviceIDs []uuid.UUID) map[uuid.UUID]sandbox.ServiceVisibility {
	metadata := make(map[uuid.UUID]sandbox.ServiceVisibility, len(serviceIDs))
	// Empty workspace pages do not need a Registry round trip.
	if len(serviceIDs) == 0 {
		return metadata
	}
	visResolver, ok := verifier.(ServiceVisibilityResolver)
	// Test or offline verifiers may intentionally omit the optional Registry listing capability.
	if !ok {
		return metadata
	}
	visibility, err := visResolver.FetchServiceVisibility(ctx, serviceIDs, apiKey)
	// Registry outages must not turn a durable local workspace into an unavailable page.
	if err != nil {
		slog.WarnContext(ctx, "fetchServiceCardMetadataForListing: FetchServiceVisibility failed", slog.Any("error", err))
		return metadata
	}
	return visibility
}

// displaySlug qualifies vis.Slug with its owning provider when the caller
// doesn't own the service. Registry slugs are only unique per-account, so a
// bare slug for a service someone else owns either 404s against
// `service <slug> show` or -- worse -- silently resolves to a different,
// same-named service the caller happens to own themselves. The Registry's own slug field is always bare regardless of
// ownership; provider qualification is something every caller (CLI included,
// see splitProviderQualifiedServiceRef) has to add on its own using the
// separate `provider`/`is_owner` fields, exactly as done here.
//
// A non-owned service only gets a slug at all when it's public: Registry's
// own slug lookup (resolveAccountScopedService) resolves a provider-qualified
// reference "only if it's public or the caller owns it" -- printing
// "@provider/slug" for a private service someone else owns would produce a
// reference that looks usable but 404s the moment it's actually run through
// `service <slug> show`. Returning "" here degrades that row to the CLI's
// existing UUID fallback instead of handing back a dead-end slug.
func displaySlug(vis sandbox.ServiceVisibility) string {
	if vis.IsOwner {
		return vis.Slug
	}
	if vis.IsPublic && vis.Provider.Handle != "" {
		return "@" + vis.Provider.Handle + "/" + vis.Slug
	}
	return ""
}

func listedServiceIDs(services []store.WorkspaceService) []uuid.UUID {
	ids := make([]uuid.UUID, len(services))
	for i := range services {
		ids[i] = services[i].ServiceID
	}
	return ids
}

// removeServiceHandler handles DELETE /workspace/services/{id}.
// Like addServiceHandler, it emits an OTEL span because removing a service is
// a workspace-wide admin action with compliance-level audit requirements.
func removeServiceHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.workspace.remove_service")
		defer span.End()
		span.SetAttributes(attribute.String("user_action", "workspace.remove_service"), attribute.String("outcome", "failed"))

		accountID, err := controlActorAccount(ctx)
		// Authentication rejection remains observable before route identity is trusted.
		if err != nil {
			writeWorkspaceConfigError(w, workspaceConfigHTTPError{
				status: http.StatusUnauthorized, code: "authentication_required", message: "A valid Engine credential is required to remove a workspace service.",
				remediation: "Log in or provide a valid Fused credential.", phase: "request_admission", commitState: "not_committed",
			}, ctx)
			return
		}
		span.SetAttributes(attribute.String("account_id", accountID.String()))

		rawID := chi.URLParam(r, "id")
		svcID, err := uuid.Parse(rawID)
		// Invalid route identity proves no workspace mutation was attempted.
		if err != nil {
			writeWorkspaceConfigError(w, workspaceConfigHTTPError{
				status: http.StatusBadRequest, code: "invalid_workspace_service_id", message: "The workspace service ID must be a valid UUID.",
				remediation: "Use a service ID returned by the workspace service list.", phase: "request_admission", commitState: "not_committed",
			}, ctx)
			return
		}
		span.SetAttributes(attribute.String("service_id", svcID.String()))

		// Workspace resolution keeps deletion on the authenticated tenant.
		if err := verifyWorkspaceActor(ctx, accountID); err != nil {
			writeWorkspaceConfigError(w, workspaceConfigHTTPError{
				status: http.StatusInternalServerError, code: "workspace_resolution_failed", message: "The Engine could not resolve the workspace for service removal.",
				remediation: "Retry and check Engine logs if the problem continues.", phase: "workspace_resolution", commitState: "not_committed",
			}, ctx)
			return
		}

		// Store absence and ambiguous persistence failure remain separately classified.
		if err := s.RemoveWorkspaceService(ctx, svcID); err != nil {
			// Surface a 404 when the service was never in the workspace so the
			// client can distinguish "not found" from a real DB error.
			if errors.Is(err, store.ErrWorkspaceServiceNotFound) {
				recordWorkspaceServiceMutationFailure(span, "not_found", "workspace_service_not_found")
				writeWorkspaceConfigError(w, workspaceConfigHTTPError{
					status: http.StatusNotFound, code: "workspace_service_not_found", message: "The selected service is not active in this workspace.",
					remediation: "Refresh the workspace service list before retrying.", phase: "workspace_mutation", commitState: "not_committed",
				}, ctx)
				return
			}
			recordWorkspaceServiceMutationFailure(span, "failed", "workspace_service_remove_failed")
			writeWorkspaceConfigError(w, workspaceConfigHTTPError{
				status: http.StatusInternalServerError, code: "workspace_service_remove_failed", message: "The Engine could not remove the service from this workspace.",
				remediation: "Inspect the workspace service state before retrying.", phase: "workspace_mutation", commitState: "unknown",
			}, ctx)
			return
		}

		span.SetAttributes(attribute.String("outcome", "success"))
		span.SetStatus(codes.Ok, "")
		w.WriteHeader(http.StatusNoContent)
	}
}

// resolveWorkspaceID validates the caller's X-API-Key and resolves it to
// their workspace, exactly like addServiceHandler/removeServiceHandler do
// inline.
