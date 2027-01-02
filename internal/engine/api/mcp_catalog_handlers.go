package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/mcpcatalog"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/secretref"
	"github.com/google/uuid"
)

// registryMCPCatalogFetcher is optionally implemented by Registry clients that serve persisted mcp_catalog snapshots.
type registryMCPCatalogFetcher interface {
	FetchServiceMCPCatalog(context.Context, uuid.UUID, uuid.UUID, string) (*store.MCPCatalogSnapshot, error)
}

// mcpDiscoveryInput describes a bucket-scoped MCP discovery request supporting secrets, service credentials, OAuth connections, or anonymous URLs.
type mcpDiscoveryInput struct {
	URL          string `json:"url"`
	Bucket       string `json:"bucket,omitempty"`
	SecretName   string `json:"secret_name,omitempty"`
	ServiceID    string `json:"service_id,omitempty"`
	Header       string `json:"header,omitempty"`
	ConnectionID string `json:"connection_id,omitempty"`
}

// mcpSyncedBucketSummary reports lightweight metadata for each authorized bucket that has synced this service version's MCP catalog.
type mcpSyncedBucketSummary struct {
	BucketID   uuid.UUID `json:"bucket_id"`
	BucketName string    `json:"bucket_name"`
	ToolCount  int       `json:"tool_count"`
	CreatedAt  time.Time `json:"created_at"`
}

type mcpCatalogServiceCall struct {
	serviceID  uuid.UUID
	versionID  uuid.UUID
	repository store.MCPCatalogStore
}

// admitMCPCatalogService enforces control-plane actor authentication, service permission, and active workspace version membership.
func admitMCPCatalogService(w http.ResponseWriter, r *http.Request, s store.Store, permission accesscontrol.Permission) (mcpCatalogServiceCall, bool) {
	actor, ok := accesscontrol.ActorFromContext(r.Context())
	// App tokens and missing actor identities cannot access workspace control-plane MCP catalog management.
	if !ok || actor.SubjectID == uuid.Nil || actor.WorkspaceID == uuid.Nil || actor.Kind == accesscontrol.SubjectApp {
		accesscontrol.WriteAuthorizationError(w, accesscontrol.ErrAuthenticationRequired, r.Context())
		return mcpCatalogServiceCall{}, false
	}
	path, err := parseRefreshServiceContractPath(r)
	// Reject malformed service or version UUIDs in the route path.
	if err != nil {
		writeMCPCatalogError(w, r, err)
		return mcpCatalogServiceCall{}, false
	}
	err = accesscontrol.AuthorizeAll(
		r.Context(),
		accesscontrol.SnapshotAuthorizer{},
		accesscontrol.Requirement{
			Permission: permission,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: path.serviceID},
		},
	)
	// Enforce explicit service permission before checking active version state.
	if err != nil {
		accesscontrol.WriteAuthorizationError(w, err, r.Context())
		return mcpCatalogServiceCall{}, false
	}
	repository, err := activeMCPCatalogRepository(r.Context(), s, path)
	// Require the service version to be enabled in this workspace before reading or writing bucket catalogs.
	if err != nil {
		writeMCPCatalogError(w, r, err)
		return mcpCatalogServiceCall{}, false
	}
	return mcpCatalogServiceCall{
		serviceID:  path.serviceID,
		versionID:  path.serviceVersionID,
		repository: repository,
	}, true
}

// activeMCPCatalogRepository admits only an active workspace service version backed by durable MCPCatalogStore storage.
func activeMCPCatalogRepository(ctx context.Context, s store.Store, path refreshServiceContractPath) (store.MCPCatalogStore, error) {
	activeStore, ok := s.(store.WorkspaceServiceVersionStatusStore)
	// Stores without active-version status checks fail closed.
	if !ok {
		return nil, store.ErrMCPCatalogUnavailable
	}
	active, err := activeStore.IsWorkspaceServiceVersionActive(ctx, path.serviceID, path.serviceVersionID)
	// Propagate storage errors without assuming active membership.
	if err != nil {
		return nil, err
	}
	// Require workspace activation so browsable-only Registry versions cannot accumulate local bucket snapshots.
	if !active {
		return nil, refreshHTTPError{status: http.StatusNotFound, message: "Enable this service version in the workspace before syncing an MCP server."}
	}
	repository, ok := s.(store.MCPCatalogStore)
	// Require durable preview and promotion persistence.
	if !ok {
		return nil, store.ErrMCPCatalogUnavailable
	}
	return repository, nil
}

// resolveMCPCatalogBucket resolves rawRef (defaulting to "default") by UUID or name and enforces all required bucket permissions.
func resolveMCPCatalogBucket(
	ctx context.Context,
	s store.Store,
	rawRef string,
	permissions ...accesscontrol.Permission,
) (*store.Bucket, error) {
	bucketRef := strings.TrimSpace(rawRef)
	// Default omitted bucket selectors to the workspace's canonical "default" bucket.
	if bucketRef == "" {
		bucketRef = secretref.DefaultBucket
	}
	var (
		bucket *store.Bucket
		err    error
	)
	// Look up UUID selectors via GetBucket and friendly names via GetBucketByName.
	if parsedID, parseErr := uuid.Parse(bucketRef); parseErr == nil {
		// Reject explicit nil UUID selectors.
		if parsedID == uuid.Nil {
			return nil, refreshHTTPError{status: http.StatusBadRequest, message: "bucket ID cannot be nil"}
		}
		bucket, err = s.GetBucket(ctx, parsedID)
	} else {
		bucket, err = s.GetBucketByName(ctx, bucketRef)
	}
	// Map missing buckets onto an explicit 404 response.
	if errors.Is(err, store.ErrBucketNotFound) || (err == nil && bucket == nil) {
		return nil, refreshHTTPError{status: http.StatusNotFound, message: "credential bucket not found"}
	}
	// Propagate unexpected store errors fail-closed.
	if err != nil {
		return nil, err
	}
	reqs := make([]accesscontrol.Requirement, 0, len(permissions))
	for _, perm := range permissions {
		reqs = append(reqs, accesscontrol.Requirement{
			Permission: perm,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
		})
	}
	// Enforce every requested bucket permission before returning the bucket.
	if len(reqs) > 0 {
		if authErr := accesscontrol.AuthorizeAll(ctx, accesscontrol.SnapshotAuthorizer{}, reqs...); authErr != nil {
			return nil, authErr
		}
	}
	return bucket, nil
}

// GetMCPCatalogHandler returns a bucket-scoped MCP snapshot without Registry fallback.
func GetMCPCatalogHandler(s store.Store) http.HandlerFunc {
	return GetMCPCatalogHandlerWithRegistry(s, nil)
}

// GetMCPCatalogHandlerWithRegistry returns the selected bucket's synced MCP snapshot (or Registry baseline fallback) plus authorized synced-bucket summaries.
func GetMCPCatalogHandlerWithRegistry(s store.Store, fetcher registryMCPCatalogFetcher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		call, ok := admitMCPCatalogService(w, r, s, accesscontrol.PermissionServiceRead)
		// Admission failures already wrote their response.
		if !ok {
			return
		}
		ctx := r.Context()
		rawBucket := strings.TrimSpace(r.URL.Query().Get("bucket"))
		// Accept legacy bucket_id query alias identically to bucket.
		if rawBucket == "" {
			rawBucket = strings.TrimSpace(r.URL.Query().Get("bucket_id"))
		}

		var (
			snapshot *store.MCPCatalogSnapshot
			source   = "none"
			err      error
		)
		// Load the exact bucket-scoped catalog when a bucket selector was requested.
		if rawBucket != "" {
			bucket, bucketErr := resolveMCPCatalogBucket(ctx, s, rawBucket, accesscontrol.PermissionBucketUse)
			// Stop immediately on unauthorized or missing bucket references.
			if bucketErr != nil {
				writeMCPCatalogError(w, r, bucketErr)
				return
			}
			snapshot, err = call.repository.GetMCPCatalog(ctx, store.MCPCatalogScope{
				BucketID:  bucket.ID,
				ServiceID: call.serviceID,
				VersionID: call.versionID,
			})
			// Propagate storage read failures rather than pretending the bucket has no catalog.
			if err != nil {
				writeMCPCatalogError(w, r, err)
				return
			}
			// Tag bucket-owned snapshots explicitly so UI distinguishes synced bucket catalogs from Registry baselines.
			if snapshot != nil {
				snapshot.BucketName = bucket.Name
				source = "bucket"
			}
		}

		// Fall back to the Registry baseline catalog when no bucket was selected or the bucket has not synced yet.
		if snapshot == nil && fetcher != nil {
			snapshot, err = fetcher.FetchServiceMCPCatalog(ctx, call.serviceID, call.versionID, r.Header.Get("X-API-Key"))
			// Surface Registry read failures rather than hiding outages behind an empty state.
			if err != nil {
				writeMCPCatalogError(w, r, err)
				return
			}
			if snapshot != nil {
				source = "registry"
			}
		}

		allBuckets, listErr := call.repository.ListBucketMCPCatalogs(ctx, call.serviceID, call.versionID)
		// Propagate durable listing errors rather than returning truncated metadata.
		if listErr != nil {
			writeMCPCatalogError(w, r, listErr)
			return
		}
		synced := make([]mcpSyncedBucketSummary, 0, len(allBuckets))
		for _, item := range allBuckets {
			// Expose synced bucket summaries only for buckets the actor holds bucket.use permission on.
			if authorizeMCPCatalogBucket(ctx, item.BucketID) != nil {
				continue
			}
			synced = append(synced, mcpSyncedBucketSummary{
				BucketID:   item.BucketID,
				BucketName: item.BucketName,
				ToolCount:  len(item.Catalog.Tools),
				CreatedAt:  item.CreatedAt,
			})
		}

		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, map[string]any{
			"catalog":        snapshot,
			"source":         source,
			"synced_buckets": synced,
		})
	}
}

// DiscoverMCPCatalogHandler discovers an MCP server using a bucket's secret, service credential, OAuth connection, or anonymous access.
func DiscoverMCPCatalogHandler(s store.Store, masterKey []byte, fetcher registryMCPCatalogFetcher) http.HandlerFunc {
	return discoverMCPCatalogHandler(s, masterKey, mcpcatalog.DiscoverWithHeaders, fetcher)
}

// discoverMCPCatalogHandler injects protocol discovery for deterministic HTTP unit tests while production uses mcpcatalog.DiscoverWithHeaders.
func discoverMCPCatalogHandler(
	s store.Store,
	masterKey []byte,
	discover func(context.Context, string, map[string]string) (mcpcatalog.Catalog, error),
	fetcher registryMCPCatalogFetcher,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
		defer cancel()
		r = r.WithContext(ctx)

		call, ok := admitMCPCatalogService(w, r, s, accesscontrol.PermissionServiceConsume)
		// Stop before touching credentials or outbound sockets when admission fails.
		if !ok {
			return
		}
		var input mcpDiscoveryInput
		// Reject unknown fields or trailing JSON tokens.
		if err := decodeMCPCatalogBody(w, r, &input); err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}
		trimmedURL := strings.TrimSpace(input.URL)
		// Validate endpoint safety before resolving bucket secrets or OAuth tokens.
		if err := mcpcatalog.ValidateEndpoint(trimmedURL); err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}
		bucket, err := resolveMCPCatalogBucket(ctx, s, input.Bucket, accesscontrol.PermissionBucketUse, accesscontrol.PermissionBucketManage)
		// Require both bucket.use and bucket.manage to mutate a bucket's pinned MCP catalog.
		if err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}
		headers, credMeta, err := resolveBucketMCPDiscoveryHeaders(ctx, s, masterKey, bucket, input)
		// Abort before network discovery when secret or OAuth connection resolution fails.
		if err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}

		scope := store.MCPCatalogScope{
			BucketID:  bucket.ID,
			ServiceID: call.serviceID,
			VersionID: call.versionID,
		}
		prior, err := call.repository.GetMCPCatalog(ctx, scope)
		// Abort if prior bucket revision lookup fails.
		if err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}

		catalog, err := discover(ctx, trimmedURL, headers)
		// Preserve auth-required and auth-failed sentinels without persisting partial drafts.
		if err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}

		draft := store.MCPCatalogDraft{
			MCPCatalogSnapshot: store.MCPCatalogSnapshot{
				ID:           uuid.New(),
				BucketID:     bucket.ID,
				BucketName:   bucket.Name,
				SecretName:   credMeta.secretName,
				ConnectionID: credMeta.connectionID,
				EndUserRef:   credMeta.endUserRef,
				URL:          trimmedURL,
				CreatedAt:    time.Now().UTC(),
				Catalog:      catalog,
			},
			ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
		}
		before := mcpcatalog.Catalog{}
		// Diff against the bucket's prior snapshot when present, or non-deferred Registry baseline on first bucket sync.
		if prior != nil {
			draft.BaseID = &prior.ID
			before = prior.Catalog
		} else if fetcher != nil {
			if baseline, baseErr := fetcher.FetchServiceMCPCatalog(ctx, call.serviceID, call.versionID, r.Header.Get("X-API-Key")); baseErr == nil && baseline != nil && baseline.Catalog.ProtocolVersion != "deferred" {
				before = baseline.Catalog
			}
		}
		draft.Changes = mcpcatalog.Diff(before, catalog)
		// Persist the bounded draft atomically before returning it for review.
		if err = call.repository.SaveMCPCatalogDraft(ctx, scope, draft); err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, draft)
	}
}

type discoveryCredentialMeta struct {
	secretName   string
	connectionID string
	endUserRef   string
}

// resolveBucketMCPDiscoveryHeaders resolves transient discovery headers from a bucket secret, service credential, OAuth connection, or anonymous mode.
func resolveBucketMCPDiscoveryHeaders(
	ctx context.Context,
	s store.Store,
	masterKey []byte,
	bucket *store.Bucket,
	input mcpDiscoveryInput,
) (map[string]string, discoveryCredentialMeta, error) {
	secretName := strings.TrimSpace(input.SecretName)
	connIDRaw := strings.TrimSpace(input.ConnectionID)
	headerOverride := strings.TrimSpace(input.Header)

	// Reject ambiguous requests attempting to supply both a static secret and an OAuth connection simultaneously.
	if secretName != "" && connIDRaw != "" {
		return nil, discoveryCredentialMeta{}, refreshHTTPError{status: http.StatusBadRequest, message: "specify either secret_name or connection_id, not both"}
	}
	// Validate optional header overrides against RFC 9110 token grammar up front.
	if headerOverride != "" && !isValidDiscoveryHeaderName(headerOverride) {
		return nil, discoveryCredentialMeta{}, refreshHTTPError{status: http.StatusBadRequest, message: "discovery header name is invalid"}
	}
	// Anonymous discovery sends zero extra headers.
	if secretName == "" && connIDRaw == "" {
		return nil, discoveryCredentialMeta{}, nil
	}
	// Require configured 32-byte master key whenever decrypting stored secrets or OAuth tokens.
	if len(masterKey) != 32 {
		return nil, discoveryCredentialMeta{}, store.ErrMCPCatalogUnavailable
	}

	// Resolve connected-user OAuth / OIDC credentials stored inside the target bucket.
	if connIDRaw != "" {
		connID, parseErr := uuid.Parse(connIDRaw)
		// Reject malformed or nil OAuth connection UUIDs.
		if parseErr != nil || connID == uuid.Nil {
			return nil, discoveryCredentialMeta{}, refreshHTTPError{status: http.StatusBadRequest, message: "connection_id must be a valid non-nil UUID"}
		}
		// Require connection.read permission on the bucket before loading end-user connection metadata/tokens.
		if authErr := accesscontrol.AuthorizeAll(
			ctx,
			accesscontrol.SnapshotAuthorizer{},
			accesscontrol.Requirement{
				Permission: accesscontrol.PermissionConnectionRead,
				Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
			},
		); authErr != nil {
			return nil, discoveryCredentialMeta{}, authErr
		}
		conn, connErr := s.GetAuthConnectionByIDForBuckets(ctx, connID, []uuid.UUID{bucket.ID})
		// Propagate database read failures distinctly from missing connection IDs.
		if connErr != nil {
			return nil, discoveryCredentialMeta{}, connErr
		}
		// Fail closed if the connection does not belong to the target bucket.
		if conn == nil {
			return nil, discoveryCredentialMeta{}, refreshHTTPError{status: http.StatusNotFound, message: "connected OAuth account was not found in the selected bucket"}
		}
		// Reject expired OAuth access tokens with actionable reconnect guidance.
		if conn.ExpiresAt != nil && !conn.ExpiresAt.After(time.Now()) {
			return nil, discoveryCredentialMeta{}, refreshHTTPError{status: http.StatusUnprocessableEntity, message: "connected OAuth token has expired; reconnect or run an execution to refresh it"}
		}
		token, tokErr := decryptEncryptedEnvelopeValue(masterKey, conn.EncryptedDEK, conn.EncryptedAccessToken)
		// Never reflect raw decryption errors or token fragments.
		if tokErr != nil {
			return nil, discoveryCredentialMeta{}, tokErr
		}
		headerName := "Authorization"
		headerValue := formatDiscoveryAuthorizationValue(token)
		// Honor explicit non-Authorization header overrides when requested.
		if headerOverride != "" && !strings.EqualFold(headerOverride, "Authorization") {
			headerName = headerOverride
			headerValue = token
		}
		return map[string]string{headerName: headerValue}, discoveryCredentialMeta{
			connectionID: conn.ID.String(),
			endUserRef:   conn.EndUserRef,
		}, nil
	}

	// Resolve generic bucket secrets or service-scoped credentials inside the target bucket.
	var targetServiceID uuid.UUID
	if rawSvc := strings.TrimSpace(input.ServiceID); rawSvc != "" {
		parsedSvc, parseErr := uuid.Parse(rawSvc)
		// Reject malformed or nil service_id selectors.
		if parseErr != nil || parsedSvc == uuid.Nil {
			return nil, discoveryCredentialMeta{}, refreshHTTPError{status: http.StatusBadRequest, message: "service_id must be a valid non-nil UUID"}
		}
		// Enforce service.consume when borrowing a service-bound credential for discovery.
		if authErr := accesscontrol.AuthorizeAll(
			ctx,
			accesscontrol.SnapshotAuthorizer{},
			accesscontrol.Requirement{
				Permission: accesscontrol.PermissionServiceConsume,
				Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: parsedSvc},
			},
		); authErr != nil {
			return nil, discoveryCredentialMeta{}, authErr
		}
		targetServiceID = parsedSvc
	}

	var (
		sec *store.WorkspaceSecret
		err error
	)
	// Look up service-bound secrets under their exact service_id and generic bucket secrets under uuid.Nil ("secret:<name>").
	if targetServiceID != uuid.Nil {
		sec, err = s.GetSecret(ctx, bucket.ID, targetServiceID, secretName)
	} else {
		if !strings.HasPrefix(secretName, secretref.KeyPrefix) {
			sec, err = s.GetSecret(ctx, bucket.ID, uuid.Nil, secretref.KeyPrefix+secretName)
		}
		if err == nil && sec == nil {
			sec, err = s.GetSecret(ctx, bucket.ID, uuid.Nil, secretName)
		}
	}
	// Surface storage failures without exposing secret internals.
	if err != nil {
		return nil, discoveryCredentialMeta{}, err
	}
	// Return 404 when the requested secret is missing from the bucket.
	if sec == nil {
		return nil, discoveryCredentialMeta{}, refreshHTTPError{status: http.StatusNotFound, message: "credential was not found in the selected bucket"}
	}
	// Reject expired bucket secrets.
	if sec.ExpiresAt != nil && !sec.ExpiresAt.After(time.Now()) {
		return nil, discoveryCredentialMeta{}, refreshHTTPError{status: http.StatusUnprocessableEntity, message: "bucket credential has expired"}
	}
	secretVal, decErr := decryptEncryptedEnvelopeValue(masterKey, sec.EncryptedDEK, sec.EncryptedValue)
	// Stop without leaking ciphertext details on invalid or corrupted secrets.
	if decErr != nil {
		return nil, discoveryCredentialMeta{}, decErr
	}
	headerName, headerVal := resolveDiscoveryOutboundHeader(headerOverride, nil, sec, secretVal)
	return map[string]string{headerName: headerVal}, discoveryCredentialMeta{secretName: secretName}, nil
}

// decryptEncryptedEnvelopeValue adapts the shared envelope secret decryptor to MCP catalog HTTP status mapping.
func decryptEncryptedEnvelopeValue(masterKey []byte, encryptedDEK, ciphertext string) (string, error) {
	plaintext, err := decryptHeaderSafeEnvelopeSecret(masterKey, encryptedDEK, ciphertext)
	// Map DEK unwrap failures to ErrMCPCatalogUnavailable and malformed tokens to HTTP 422.
	if err != nil {
		if errors.Is(err, errEnvelopeDEKUnwrapFailed) {
			return "", store.ErrMCPCatalogUnavailable
		}
		return "", refreshHTTPError{status: http.StatusUnprocessableEntity, message: "bucket credential is invalid for HTTP header authentication"}
	}
	return plaintext, nil
}

// ApplyMCPCatalogHandler promotes a reviewed draft under its exact bucket, service, and version scope.
func ApplyMCPCatalogHandler(s store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		call, ok := admitMCPCatalogService(w, r, s, accesscontrol.PermissionServiceConsume)
		// Admission failures already wrote their response.
		if !ok {
			return
		}
		var input struct {
			Bucket  string    `json:"bucket,omitempty"`
			DraftID uuid.UUID `json:"draft_id"`
		}
		// Reject unknown fields or trailing tokens.
		if err := decodeMCPCatalogBody(w, r, &input); err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}
		// Reject nil draft UUIDs before touching storage.
		if input.DraftID == uuid.Nil {
			writeMCPCatalogError(w, r, refreshHTTPError{status: http.StatusBadRequest, message: "draft_id is required"})
			return
		}
		bucket, err := resolveMCPCatalogBucket(r.Context(), s, input.Bucket, accesscontrol.PermissionBucketUse, accesscontrol.PermissionBucketManage)
		// Recheck bucket.use and bucket.manage at promotion time.
		if err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}
		scope := store.MCPCatalogScope{
			BucketID:  bucket.ID,
			ServiceID: call.serviceID,
			VersionID: call.versionID,
		}
		snapshot, err := call.repository.ApplyMCPCatalogDraft(r.Context(), scope, input.DraftID)
		// Preserve current approved snapshot if promotion conflicts or expires.
		if err != nil {
			writeMCPCatalogError(w, r, err)
			return
		}
		snapshot.BucketName = bucket.Name
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, snapshot)
	}
}

// decodeMCPCatalogBody bounds request size and rejects trailing JSON or unknown fields.
func decodeMCPCatalogBody(w http.ResponseWriter, r *http.Request, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	decoder.DisallowUnknownFields()
	// Reject incomplete or misspelled requests before selecting credentials or a draft.
	if err := decoder.Decode(target); err != nil {
		return refreshHTTPError{status: http.StatusBadRequest, message: "invalid MCP catalog request"}
	}
	// A second JSON value must never influence a supposedly reviewed action.
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return refreshHTTPError{status: http.StatusBadRequest, message: "invalid MCP catalog request"}
	}
	return nil
}

// authorizeMCPCatalogBucket requires explicit bucket.use access for metadata obtained through a bucket's credential.
func authorizeMCPCatalogBucket(ctx context.Context, id uuid.UUID) error {
	// Anonymous Registry baselines have no bucket ID.
	if id == uuid.Nil {
		return nil
	}
	return accesscontrol.AuthorizeAll(
		ctx,
		accesscontrol.SnapshotAuthorizer{},
		accesscontrol.Requirement{
			Permission: accesscontrol.PermissionBucketUse,
			Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: id},
		},
	)
}

// writeMCPCatalogError emits stable user guidance without returning raw provider URLs, bodies, tokens, or database diagnostics.
func writeMCPCatalogError(w http.ResponseWriter, r *http.Request, err error) {
	// Permission failures retain the application's standard missing-grant response.
	if errors.Is(err, accesscontrol.ErrPermissionDenied) || errors.Is(err, accesscontrol.ErrAuthenticationRequired) {
		accesscontrol.WriteAuthorizationError(w, err, r.Context())
		return
	}
	status, code, message := http.StatusInternalServerError, "mcp_catalog_failed", "The MCP catalog could not be saved or loaded. Reload the saved catalog before retrying."
	var input refreshHTTPError
	// Map local validation, conflict, endpoint, and upstream discovery auth errors deterministically.
	switch {
	case errors.As(err, &input):
		status, code, message = input.status, "mcp_catalog_request_invalid", input.message
	case errors.Is(err, store.ErrMCPCatalogConflict):
		status, code, message = http.StatusConflict, "mcp_catalog_preview_stale", store.ErrMCPCatalogConflict.Error()
	case errors.Is(err, mcpcatalog.ErrEndpoint):
		status, code, message = http.StatusBadRequest, "mcp_catalog_endpoint_invalid", mcpcatalog.ErrEndpoint.Error()
	case errors.Is(err, mcpcatalog.ErrInvalidCatalog):
		status, code, message = http.StatusUnprocessableEntity, "mcp_catalog_invalid", mcpcatalog.ErrInvalidCatalog.Error()
	case errors.Is(err, mcpcatalog.ErrAuthenticatedDiscoveryUnsupported):
		status, code, message = http.StatusUnprocessableEntity, "mcp_catalog_auth_required", mcpcatalog.ErrAuthenticatedDiscoveryUnsupported.Error()
	case errors.Is(err, mcpcatalog.ErrDiscoveryAuthFailed):
		status, code, message = http.StatusUnprocessableEntity, "mcp_catalog_auth_failed", mcpcatalog.ErrDiscoveryAuthFailed.Error()
	case errors.Is(err, mcpcatalog.ErrDiscovery):
		status, code, message = http.StatusBadGateway, "mcp_catalog_discovery_failed", mcpcatalog.ErrDiscovery.Error()
	}
	writeWorkspaceConfigError(w, workspaceConfigHTTPError{
		status:      status,
		code:        code,
		message:     strings.TrimSpace(message),
		remediation: "Check the selected bucket credential or endpoint and discover again.",
	}, r.Context())
}
