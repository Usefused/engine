package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/engine/mcpcatalog"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/secretref"
	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

const (
	// RegistryTargetHeader allows CLI/UI callers to opt into 'cloud' (or 'local') when Hybrid mode is configured.
	RegistryTargetHeader = "X-Fused-Registry-Target"
	// RegistrySourceHeader reports whether 'local' or 'cloud' Registry fulfilled a proxied request.
	RegistrySourceHeader = "X-Fused-Registry-Source"

	maxHybridGraphQLBodyBytes = 4 << 20  // 4 MiB ceiling for proxied GraphQL queries
	maxHybridImportBodyBytes  = 32 << 20 // 32 MiB ceiling for spec import payloads inspected for --cloud visibility
)

// HybridRegistryProxy routes Engine proxy requests Local-first with strict permission-gated Cloud fallback.
type HybridRegistryProxy struct {
	cloud     *RegistryProxy
	local     *RegistryProxy
	store     store.Store
	masterKey []byte
}

// NewHybridRegistryProxy binds Local and Cloud Registry proxies behind the shared Forwarder contract.
func NewHybridRegistryProxy(cloud, local *RegistryProxy, s store.Store) *HybridRegistryProxy {
	return &HybridRegistryProxy{cloud: cloud, local: local, store: s}
}

// isLoopbackRegistryProxy reports whether a single-Registry proxy points to a co-located loopback Registry instance.
func isLoopbackRegistryProxy(proxy *RegistryProxy) bool {
	// Reject nil proxies or unparsed target URLs fail-closed.
	if proxy == nil || proxy.target == nil {
		return false
	}
	host := strings.TrimSpace(proxy.target.Hostname())
	// Admit localhost explicitly alongside literal IPv4/IPv6 loopback addresses.
	if strings.EqualFold(host, "localhost") {
		return true
	}
	parsedIP := net.ParseIP(host)
	return parsedIP != nil && parsedIP.IsLoopback()
}

// WithWorkspaceSecrets attaches workspace secret storage and the 32-byte master key for local-only authenticated URL discovery.
func (p *HybridRegistryProxy) WithWorkspaceSecrets(s store.Store, masterKey []byte) *HybridRegistryProxy {
	// Guard against nil receivers so optional builder chaining cannot panic.
	if p == nil {
		return nil
	}
	// Replace the backing store when provided while preserving any store already passed to NewHybridRegistryProxy.
	if s != nil {
		p.store = s
	}
	// Clone the 32-byte master key defensively so external slice mutations cannot corrupt decryption state.
	if len(masterKey) > 0 {
		p.masterKey = append([]byte(nil), masterKey...)
	} else {
		p.masterKey = nil
	}
	return p
}

// Forward dispatches GraphQL and REST requests according to Enterprise entitlement, pinned service origin, and Cloud permissions.
func (p *HybridRegistryProxy) Forward(w http.ResponseWriter, r *http.Request, stripPrefix string) {
	// Degrade cleanly to single-Registry forwarding when no separate Local Registry proxy is configured,
	// resolving discovery_auth ONLY when paired with a loopback self-hosted Registry and never on --cloud or remote Cloud URLs.
	if p.local == nil {
		// Inspect import plan payloads so discovery_auth references never cross to Fused Cloud Registry.
		if isImportPlanRequest(r) {
			body, ok := readBoundedProxyBody(w, r, maxHybridImportBodyBytes, "invalid_import_request", "The import request body could not be read.")
			// Abort immediately if the import plan body is unreadable or exceeds maxHybridImportBodyBytes.
			if !ok {
				return
			}
			topLevel, rawDiscoveryAuth, hasDiscoveryAuth, malformed := extractDiscoveryAuthField(body)
			// Reject malformed JSON when discovery_auth was present in the payload bytes.
			if malformed {
				writeControlAPIError(w, r.Context(), http.StatusBadRequest, "invalid_import_request", "The import request body is not valid JSON.", "Send a valid JSON payload.")
				return
			}
			if hasDiscoveryAuth {
				explicitTarget := normalizedRegistryTarget(r.Header.Get(RegistryTargetHeader))
				// Block discovery_auth whenever --cloud was requested or the single Registry target is not a local loopback instance.
				if explicitTarget == sandbox.RegistrySourceCloud || !isLoopbackRegistryProxy(p.cloud) {
					writeAuthenticatedDiscoveryCloudUnsupported(w, r.Context())
					return
				}
				updatedBody, resolved := p.rewritePlanWithDiscoveryHeaders(w, r.Context(), topLevel, rawDiscoveryAuth)
				// Stop without contacting Registry if bucket RBAC, lookup, or secret decryption failed.
				if !resolved {
					return
				}
				p.cloud.Forward(w, cloneRequestWithBody(r, updatedBody), stripPrefix)
				return
			}
			r = cloneRequestWithBody(r, body)
		}
		p.cloud.Forward(w, r, stripPrefix)
		return
	}
	// Account, billing, leads, and legacy credit routes always belong to Fused Cloud Registry.
	if isCloudOnlyProxyPath(r.URL.Path) {
		w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceCloud)
		p.cloud.Forward(w, stripTargetHeader(r), stripPrefix)
		return
	}
	if r.URL.Path == "/graphql" {
		p.forwardHybridGraphQL(w, r, stripPrefix)
		return
	}
	if isImportOrDiscoveryPath(r.URL.Path) {
		p.forwardHybridImport(w, r, stripPrefix)
		return
	}
	p.forwardHybridServiceREST(w, r, stripPrefix)
}

// ForwardAndInspect enforces Hybrid import/delete routing while preserving post-2xx response inspection.
func (p *HybridRegistryProxy) ForwardAndInspect(w http.ResponseWriter, r *http.Request, stripPrefix string, onSuccess func(response *http.Response, body []byte)) {
	if p.local == nil {
		p.cloud.ForwardAndInspect(w, r, stripPrefix, onSuccess)
		return
	}
	target, ok := p.admitImportOrMutationTarget(w, r)
	if !ok {
		return
	}
	cleaned := stripTargetHeader(r.WithContext(sandbox.WithRegistryTarget(r.Context(), target)))
	w.Header().Set(RegistrySourceHeader, target)
	if target == sandbox.RegistrySourceCloud {
		p.cloud.ForwardAndInspect(w, cleaned, stripPrefix, onSuccess)
		return
	}
	p.local.ForwardAndInspect(w, cleaned, stripPrefix, onSuccess)
}

// AdmitImportApplyTarget validates Enterprise Local Registry or --cloud permission before import preflight runs.
func AdmitImportApplyTarget(proxy Forwarder, w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	hybrid, ok := proxy.(*HybridRegistryProxy)
	// Non-hybrid Engines always target Fused Cloud Registry without extra target headers.
	if !ok || hybrid.local == nil {
		return r, true
	}
	target, admitted := hybrid.admitImportTarget(w, r, false)
	if !admitted {
		return nil, false
	}
	return r.WithContext(sandbox.WithRegistryTarget(r.Context(), target)), true
}

// forwardHybridGraphQL executes Local-first GraphQL reads with strict permission-gated Cloud fallback on misses.
func (p *HybridRegistryProxy) forwardHybridGraphQL(w http.ResponseWriter, r *http.Request, stripPrefix string) {
	explicitTarget := normalizedRegistryTarget(r.Header.Get(RegistryTargetHeader))
	if explicitTarget == sandbox.RegistrySourceCloud {
		if !requireCloudPermission(w, r.Context(), accesscontrol.PermissionCatalogueCloudRead) {
			return
		}
		w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceCloud)
		p.cloud.Forward(w, stripTargetHeader(r), stripPrefix)
		return
	}
	if !requireLocalRegistryEntitled(w, r.Context()) {
		return
	}
	body, ok := readBoundedProxyBody(w, r, maxHybridGraphQLBodyBytes, "invalid_graphql_request_body", "The GraphQL request body could not be read.")
	if !ok {
		return
	}

	localReq := cloneRequestWithBody(stripTargetHeader(r), body)
	localRec := newBufferedResponseWriter()
	p.local.Forward(localRec, localReq, stripPrefix)

	// Return immediately when Local Registry succeeded with non-empty data or when Cloud fallback is disallowed.
	if localRec.status != http.StatusOK || !graphqlResponseIsMiss(localRec.body.Bytes()) || explicitTarget == sandbox.RegistrySourceLocal || !ActorHasCloudReadPermission(r.Context()) {
		localRec.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceLocal)
		localRec.flushTo(w)
		return
	}

	cloudReq := cloneRequestWithBody(stripTargetHeader(r), body)
	w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceCloud)
	p.cloud.Forward(w, cloudReq, stripPrefix)
}

// forwardHybridImport routes spec imports to Local Registry by default, allowing --cloud only with permission and public visibility,
// and resolves workspace bucket secrets locally for POST /integrations/import/plan when discovery_auth is supplied.
func (p *HybridRegistryProxy) forwardHybridImport(w http.ResponseWriter, r *http.Request, stripPrefix string) {
	// Handle POST /integrations/import/plan explicitly so discovery_auth fails closed on Cloud and resolves locally without overhead on normal plans.
	if isImportPlanRequest(r) {
		p.forwardHybridImportPlan(w, r, stripPrefix)
		return
	}
	enforcePublicOnCloud := r.Method == http.MethodPost && r.URL.Path == "/integrations/start"
	target, ok := p.admitImportTarget(w, r, enforcePublicOnCloud)
	// Stop immediately when target entitlement, permission, or public-visibility admission fails.
	if !ok {
		return
	}
	cleaned := stripTargetHeader(r)
	w.Header().Set(RegistrySourceHeader, target)
	// Forward Cloud-targeted non-plan import calls strictly to Fused Cloud Registry.
	if target == sandbox.RegistrySourceCloud {
		p.cloud.Forward(w, cleaned, stripPrefix)
		return
	}
	p.local.Forward(w, cleaned, stripPrefix)
}

// forwardHybridImportPlan inspects POST /integrations/import/plan for optional discovery_auth, blocking Cloud forwarding
// of workspace secrets and injecting resolved discovery_headers for Local Registry plans.
func (p *HybridRegistryProxy) forwardHybridImportPlan(w http.ResponseWriter, r *http.Request, stripPrefix string) {
	body, ok := readBoundedProxyBody(w, r, maxHybridImportBodyBytes, "invalid_import_request", "The import request body could not be read.")
	// Abort before target admission or forwarding when the request body cannot be read within bounds.
	if !ok {
		return
	}
	topLevel, rawDiscoveryAuth, hasDiscoveryAuth, malformedJSON := extractDiscoveryAuthField(body)
	target := normalizedRegistryTarget(r.Header.Get(RegistryTargetHeader))

	// Enforce Cloud publish permission, block discovery_auth fail-closed, and require public visibility on --cloud plans.
	if target == sandbox.RegistrySourceCloud {
		// Check catalogue.cloud.publish first so unauthorized actors always receive 403 Forbidden.
		if !requireCloudPermission(w, r.Context(), accesscontrol.PermissionCatalogueCloudPublish) {
			return
		}
		// Reject corrupted JSON payloads that contained a discovery_auth token so they cannot slip past inspection.
		if malformedJSON {
			writeControlAPIError(w, r.Context(), http.StatusBadRequest, "invalid_import_request", "The import request body is not valid JSON.", "Send a valid JSON payload.")
			return
		}
		// Workspace secrets must never leave the local Engine/Registry boundary on --cloud import plans.
		if hasDiscoveryAuth {
			writeAuthenticatedDiscoveryCloudUnsupported(w, r.Context())
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		// Enforce public visibility on normal unauthenticated --cloud import plans.
		if !ensurePublicCloudImportBody(w, r) {
			return
		}
		w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceCloud)
		p.cloud.Forward(w, cloneRequestWithBody(stripTargetHeader(r), body), stripPrefix)
		return
	}

	// Local Registry plans require an active Enterprise Local Registry entitlement.
	if !requireLocalRegistryEntitled(w, r.Context()) {
		return
	}
	// Reject malformed JSON when discovery_auth appeared in the body bytes.
	if malformedJSON {
		writeControlAPIError(w, r.Context(), http.StatusBadRequest, "invalid_import_request", "The import request body is not valid JSON.", "Send a valid JSON payload.")
		return
	}
	// Forward normal import plans byte-for-byte unchanged with zero re-encoding overhead when discovery_auth is absent.
	if !hasDiscoveryAuth {
		w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceLocal)
		p.local.Forward(w, cloneRequestWithBody(stripTargetHeader(r), body), stripPrefix)
		return
	}

	updatedBody, resolved := p.rewritePlanWithDiscoveryHeaders(w, r.Context(), topLevel, rawDiscoveryAuth)
	// Stop without contacting Local Registry if bucket authorization, lookup, or secret decryption failed.
	if !resolved {
		return
	}
	w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceLocal)
	p.local.Forward(w, cloneRequestWithBody(stripTargetHeader(r), updatedBody), stripPrefix)
}

// discoveryAuthPayload models the optional CLI- or UI-supplied workspace secret selector on POST /integrations/import/plan.
type discoveryAuthPayload struct {
	Bucket    string `json:"bucket"`
	Secret    string `json:"secret"`
	ServiceID string `json:"service_id"`
	Header    string `json:"header"`
}

// isImportPlanRequest reports whether r targets POST /integrations/import/plan.
func isImportPlanRequest(r *http.Request) bool {
	return r != nil && r.Method == http.MethodPost && r.URL.Path == "/integrations/import/plan"
}

// writeAuthenticatedDiscoveryCloudUnsupported writes the deterministic HTTP 400 error when discovery_auth targets Fused Cloud Registry.
func writeAuthenticatedDiscoveryCloudUnsupported(w http.ResponseWriter, ctx context.Context) {
	writeControlAPIError(
		w,
		ctx,
		http.StatusBadRequest,
		"authenticated_discovery_cloud_unsupported",
		"Authenticated URL discovery cannot forward workspace bucket secrets to Cloud Registry.",
		"Omit --cloud to run authenticated URL discovery through your Local Registry, or discover a public unauthenticated URL.",
	)
}

// extractDiscoveryAuthField inspects a bounded JSON plan payload for a non-null top-level "discovery_auth" field,
// skipping JSON decoding completely when the key does not appear in body.
func extractDiscoveryAuthField(body []byte) (map[string]json.RawMessage, json.RawMessage, bool, bool) {
	// Fast-path normal plans without allocating a top-level JSON map when "discovery_auth" is absent from the payload bytes.
	if !bytes.Contains(body, []byte(`"discovery_auth"`)) {
		return nil, nil, false, false
	}
	var topLevel map[string]json.RawMessage
	// Fail closed as malformed JSON if the body mentions "discovery_auth" but does not parse as a top-level JSON object.
	if err := json.Unmarshal(body, &topLevel); err != nil || topLevel == nil {
		return nil, nil, false, true
	}
	raw, exists := topLevel["discovery_auth"]
	// Ignore false-positive substring matches inside string literals when no top-level discovery_auth property exists.
	if !exists {
		return topLevel, nil, false, false
	}
	trimmed := bytes.TrimSpace(raw)
	// Treat explicit JSON null identically to an omitted discovery_auth field.
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return topLevel, nil, false, false
	}
	return topLevel, trimmed, true, false
}

// rewritePlanWithDiscoveryHeaders authorizes bucket use, decrypts the requested workspace secret, resolves the outbound
// discovery header name/value, strips discovery_auth, and injects discovery_headers for Local Registry execution.
func (p *HybridRegistryProxy) rewritePlanWithDiscoveryHeaders(
	w http.ResponseWriter,
	ctx context.Context,
	topLevel map[string]json.RawMessage,
	rawDiscoveryAuth json.RawMessage,
) ([]byte, bool) {
	var authInput discoveryAuthPayload
	dec := json.NewDecoder(bytes.NewReader(rawDiscoveryAuth))
	dec.DisallowUnknownFields()
	// Reject unknown fields or non-object discovery_auth values before touching secret storage.
	if err := dec.Decode(&authInput); err != nil {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_discovery_auth", "The discovery_auth payload is invalid.", "Provide a secret name and optional bucket, service_id, and header fields.")
		return nil, false
	}
	// Reject trailing JSON tokens after the discovery_auth object.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_discovery_auth", "The discovery_auth payload is invalid.", "Provide a single valid discovery_auth JSON object.")
		return nil, false
	}

	secretName := strings.TrimSpace(authInput.Secret)
	// Require a non-empty secret name free of control characters.
	if secretName == "" || strings.ContainsAny(secretName, "\r\n\x00") {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_discovery_auth", "A valid bucket secret name is required for authenticated URL discovery.", "Pass a non-empty secret name stored in the target credential bucket.")
		return nil, false
	}

	serviceID, ok := parseDiscoveryServiceID(w, ctx, authInput.ServiceID)
	// Reject malformed or nil service_id selectors before looking up buckets or secrets.
	if !ok {
		return nil, false
	}

	headerOverride := strings.TrimSpace(authInput.Header)
	// Validate explicit header overrides against RFC 9110 token rules before looking up secrets.
	if headerOverride != "" && !isValidDiscoveryHeaderName(headerOverride) {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_discovery_header", "The discovery authentication header name is invalid.", "Use a valid HTTP header token without spaces, colons, or control characters.")
		return nil, false
	}

	actor, hasActor := accesscontrol.ActorFromContext(ctx)
	// Require an authenticated workspace control actor before resolving or authorizing any bucket credential.
	if !hasActor || actor.SubjectID == uuid.Nil || actor.WorkspaceID == uuid.Nil {
		accesscontrol.WriteAuthorizationError(w, accesscontrol.ErrAuthenticationRequired, ctx)
		return nil, false
	}

	// Fail closed when workspace secret storage or a valid 32-byte AES-256 master key is not wired on the proxy.
	if p.store == nil || len(p.masterKey) != 32 {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "discovery_secrets_unavailable", "Workspace bucket secret decryption is not configured on this Engine.", "Verify Engine store and master key configuration before retrying.")
		return nil, false
	}

	bucket, ok := p.resolveAuthorizedDiscoveryBucket(w, ctx, authInput.Bucket)
	// Stop immediately when the bucket is missing or the actor lacks bucket.use permission.
	if !ok {
		return nil, false
	}

	// Require service.consume in addition to bucket.use whenever discovery borrows a service-scoped credential.
	if serviceID != uuid.Nil && !authorizeDiscoveryServiceCredential(w, ctx, serviceID) {
		return nil, false
	}

	secretRow, ok := p.loadDiscoveryBucketSecret(w, ctx, bucket.ID, serviceID, secretName)
	// Stop immediately when the named secret does not exist in the resolved bucket.
	if !ok {
		return nil, false
	}

	secretVal, ok := p.decryptDiscoverySecretValue(w, ctx, secretRow)
	// Stop without reflecting secret bytes when the stored credential is expired, unreadable, or header-unsafe.
	if !ok {
		return nil, false
	}

	headerName, headerVal := resolveDiscoveryOutboundHeader(headerOverride, topLevel["overlay_content"], secretRow, secretVal)
	rawHeaders, err := json.Marshal(map[string]string{headerName: headerVal})
	// Fail closed if outbound header map serialization fails unexpectedly.
	if err != nil {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_discovery_auth", "Failed to encode discovery authentication headers.", "Check the discovery header configuration and retry.")
		return nil, false
	}

	delete(topLevel, "discovery_auth")
	topLevel["discovery_headers"] = rawHeaders
	updatedBody, err := json.Marshal(topLevel)
	// Fail closed if re-encoding the rewritten plan JSON fails.
	if err != nil {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_import_request", "Failed to encode the import plan request.", "Send a valid import plan payload and retry.")
		return nil, false
	}
	return updatedBody, true
}

// resolveAuthorizedDiscoveryBucket resolves bucketRef (defaulting to "default") by UUID or name and enforces bucket.use permission.
func (p *HybridRegistryProxy) resolveAuthorizedDiscoveryBucket(w http.ResponseWriter, ctx context.Context, rawBucketRef string) (*store.Bucket, bool) {
	bucketRef := strings.TrimSpace(rawBucketRef)
	// Default omitted bucket selectors to the workspace's canonical "default" bucket.
	if bucketRef == "" {
		bucketRef = secretref.DefaultBucket
	}

	var (
		bucket *store.Bucket
		err    error
	)
	// Resolve valid UUID selectors via GetBucket and friendly names via GetBucketByName.
	if parsedID, parseErr := uuid.Parse(bucketRef); parseErr == nil {
		// Reject the all-zero nil UUID explicitly as an invalid bucket reference.
		if parsedID == uuid.Nil {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_discovery_auth", "The discovery bucket UUID cannot be nil.", "Provide a valid bucket name or non-nil bucket UUID.")
			return nil, false
		}
		bucket, err = p.store.GetBucket(ctx, parsedID)
	} else {
		bucket, err = p.store.GetBucketByName(ctx, bucketRef)
	}

	// Return a clean 404 when the target bucket does not exist.
	if errors.Is(err, store.ErrBucketNotFound) || (err == nil && bucket == nil) {
		writeControlAPIError(w, ctx, http.StatusNotFound, "bucket_not_found", "The credential bucket for authenticated URL discovery was not found.", "Create the bucket or specify an existing bucket name or ID.")
		return nil, false
	}
	// Avoid leaking raw database errors when bucket lookup fails unexpectedly.
	if err != nil {
		writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "bucket_lookup_failed", "The credential bucket could not be loaded.", "Retry the import plan request shortly.")
		return nil, false
	}

	req := accesscontrol.Requirement{
		Permission: accesscontrol.PermissionBucketUse,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: bucket.ID},
	}
	accesscontrol.CaptureRequiredPermissions(ctx, []accesscontrol.Requirement{req})
	// Require explicit bucket.use permission before reading any secret from the resolved bucket.
	if authErr := accesscontrol.AuthorizeAll(ctx, accesscontrol.SnapshotAuthorizer{}, req); authErr != nil {
		accesscontrol.CaptureMissingPermissions(ctx, accesscontrol.MissingRequirements(authErr))
		accesscontrol.WriteAuthorizationError(w, authErr, ctx)
		return nil, false
	}
	return bucket, true
}

// parseDiscoveryServiceID validates an optional service_id selector, returning uuid.Nil when omitted for generic bucket secrets.
func parseDiscoveryServiceID(w http.ResponseWriter, ctx context.Context, rawServiceID string) (uuid.UUID, bool) {
	trimmed := strings.TrimSpace(rawServiceID)
	// Empty service_id selects generic service-independent bucket secrets (service_id = uuid.Nil).
	if trimmed == "" {
		return uuid.Nil, true
	}
	parsedID, err := uuid.Parse(trimmed)
	// Reject non-UUID strings or explicit nil UUIDs so service-scoped lookups remain unambiguous.
	if err != nil || parsedID == uuid.Nil {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_discovery_auth", "The discovery service_id must be a valid non-nil UUID.", "Select a valid service credential or omit service_id for generic bucket secrets.")
		return uuid.Nil, false
	}
	return parsedID, true
}

// authorizeDiscoveryServiceCredential enforces service.consume before allowing discovery to read a service-bound bucket credential.
func authorizeDiscoveryServiceCredential(w http.ResponseWriter, ctx context.Context, serviceID uuid.UUID) bool {
	req := accesscontrol.Requirement{
		Permission: accesscontrol.PermissionServiceConsume,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceService, ID: serviceID},
	}
	accesscontrol.CaptureRequiredPermissions(ctx, []accesscontrol.Requirement{req})
	// Require explicit service.consume permission so actors cannot borrow credentials belonging to inaccessible services.
	if authErr := accesscontrol.AuthorizeAll(ctx, accesscontrol.SnapshotAuthorizer{}, req); authErr != nil {
		accesscontrol.CaptureMissingPermissions(ctx, accesscontrol.MissingRequirements(authErr))
		accesscontrol.WriteAuthorizationError(w, authErr, ctx)
		return false
	}
	return true
}

// loadDiscoveryBucketSecret loads either a service-bound credential (when serviceID != uuid.Nil) or a generic bucket secret from bucketID.
func (p *HybridRegistryProxy) loadDiscoveryBucketSecret(w http.ResponseWriter, ctx context.Context, bucketID, serviceID uuid.UUID, secretName string) (*store.WorkspaceSecret, bool) {
	var (
		sec *store.WorkspaceSecret
		err error
	)
	// Service-bound credentials (such as a service's stored bearerAuth or API key) live under their exact service_id and key_name.
	if serviceID != uuid.Nil {
		sec, err = p.store.GetSecret(ctx, bucketID, serviceID, secretName)
	} else {
		// Generic bucket secrets created via fused-cli or workspace apply live under secretref.KeyPrefix ("secret:").
		if !strings.HasPrefix(secretName, secretref.KeyPrefix) {
			sec, err = p.store.GetSecret(ctx, bucketID, uuid.Nil, secretref.KeyPrefix+secretName)
		}
		// Fall back to exact keyName lookup when already prefixed or stored unprefixed in direct store fixtures.
		if err == nil && sec == nil {
			sec, err = p.store.GetSecret(ctx, bucketID, uuid.Nil, secretName)
		}
	}
	// Surface unexpected storage failures without exposing internal diagnostics or secret metadata.
	if err != nil {
		writeControlAPIError(w, ctx, http.StatusServiceUnavailable, "discovery_secret_lookup_failed", "The discovery credential could not be loaded from the bucket.", "Retry the import plan request shortly.")
		return nil, false
	}
	// Return a clean 404 when the requested secret key is absent from the bucket.
	if sec == nil {
		// Give remediation tailored to whether the caller selected a service credential or a generic bucket secret.
		if serviceID != uuid.Nil {
			writeControlAPIError(w, ctx, http.StatusNotFound, "discovery_secret_not_found", "The requested service credential was not found in the credential bucket.", "Save the service credential in the selected bucket or choose another credential.")
			return nil, false
		}
		writeControlAPIError(w, ctx, http.StatusNotFound, "discovery_secret_not_found", "The requested secret was not found in the credential bucket.", "Set the bucket secret with `fused-cli bucket secret set` and retry.")
		return nil, false
	}
	return sec, true
}

var (
	errEnvelopeDEKUnwrapFailed    = errors.New("envelope dek unwrap failed")
	errEnvelopeHeaderTokenInvalid = errors.New("envelope header token invalid")
)

// decryptHeaderSafeEnvelopeSecret unwraps encryptedDEK with masterKey, decrypts ciphertext, and enforces HTTP header token safety.
func decryptHeaderSafeEnvelopeSecret(masterKey []byte, encryptedDEK, ciphertext string) (string, error) {
	dek, err := store.UnwrapDEK(masterKey, encryptedDEK)
	// Distinguish key-unwrapping failures from token-format errors without exposing key material.
	if err != nil {
		return "", errEnvelopeDEKUnwrapFailed
	}
	plaintext, err := store.DecryptWithDEK(dek, ciphertext)
	// Enforce non-empty, bounded, control-character-free HTTP header token rules via mcpcatalog.ValidToken.
	if err != nil || !mcpcatalog.ValidToken(plaintext) {
		return "", errEnvelopeHeaderTokenInvalid
	}
	return plaintext, nil
}

// decryptDiscoverySecretValue enforces secret expiration, decrypts the stored value, and rejects empty or control-char values.
func (p *HybridRegistryProxy) decryptDiscoverySecretValue(w http.ResponseWriter, ctx context.Context, sec *store.WorkspaceSecret) (string, bool) {
	// Reject expired bucket secrets so stale credentials cannot authenticate discovery probes.
	if sec.ExpiresAt != nil && !sec.ExpiresAt.After(time.Now()) {
		writeControlAPIError(w, ctx, http.StatusBadRequest, "discovery_secret_expired", "The bucket credential for authenticated URL discovery has expired.", "Rotate the expired secret in the credential bucket and retry.")
		return "", false
	}
	secretVal, err := decryptHeaderSafeEnvelopeSecret(p.masterKey, sec.EncryptedDEK, sec.EncryptedValue)
	// Map DEK unwrap failures and invalid HTTP header token payloads to sanitized control-API diagnostics.
	if err != nil {
		if errors.Is(err, errEnvelopeDEKUnwrapFailed) {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_discovery_secret", "The bucket credential could not be decrypted.", "Re-save the secret in the credential bucket or check Engine master-key configuration.")
		} else {
			writeControlAPIError(w, ctx, http.StatusBadRequest, "invalid_discovery_secret", "The bucket credential is invalid for HTTP header authentication.", "Store a non-empty single-line secret without CR, LF, or NUL characters.")
		}
		return "", false
	}
	return secretVal, true
}

// resolveDiscoveryOutboundHeader selects the outbound discovery header name and formatted value from an explicit override,
// an apiKey header entry in overlay_content, a service api_key credential's key_name, or the default Authorization Bearer header.
func resolveDiscoveryOutboundHeader(headerOverride string, rawOverlay json.RawMessage, sec *store.WorkspaceSecret, secretVal string) (string, string) {
	// Honor an explicit caller header name first when provided.
	if headerOverride != "" {
		// Prefix Authorization secrets with "Bearer " unless the secret already begins with Bearer or Basic.
		if strings.EqualFold(headerOverride, "Authorization") {
			return headerOverride, formatDiscoveryAuthorizationValue(secretVal)
		}
		return headerOverride, secretVal
	}
	// When no explicit header was passed, inspect overlay_content's first auth_configs entry for a header API key.
	if keyName := extractOverlayHeaderAPIKeyName(rawOverlay); keyName != "" {
		return keyName, secretVal
	}
	// Service-bound api_key credentials whose key_name is a valid HTTP header token (such as X-API-Key) default to that header.
	if sec != nil && (strings.EqualFold(sec.CredentialType, "api_key") || strings.EqualFold(sec.CredentialType, "apiKey")) && isValidDiscoveryHeaderName(sec.KeyName) {
		return sec.KeyName, secretVal
	}
	return "Authorization", formatDiscoveryAuthorizationValue(secretVal)
}

// formatDiscoveryAuthorizationValue prefixes raw tokens with "Bearer " unless secretVal already starts with "Bearer " or "Basic ".
func formatDiscoveryAuthorizationValue(secretVal string) string {
	// Preserve pre-formatted Bearer or Basic authorization values without double-prefixing.
	if (len(secretVal) >= 7 && strings.EqualFold(secretVal[:7], "Bearer ")) ||
		(len(secretVal) >= 6 && strings.EqualFold(secretVal[:6], "Basic ")) {
		return secretVal
	}
	return "Bearer " + secretVal
}

// extractOverlayHeaderAPIKeyName parses optional YAML/JSON overlay_content and returns auth_configs[0].key_name
// when the first auth config declares a valid header-located apiKey scheme.
func extractOverlayHeaderAPIKeyName(rawOverlay json.RawMessage) string {
	// Skip parsing when overlay_content is omitted or null.
	if len(rawOverlay) == 0 {
		return ""
	}
	var overlayContent string
	// Ignore non-string or blank overlay_content fields cleanly.
	if json.Unmarshal(rawOverlay, &overlayContent) != nil || strings.TrimSpace(overlayContent) == "" {
		return ""
	}
	var overlayDoc struct {
		AuthConfigs []struct {
			Type     string `json:"type" yaml:"type"`
			Location string `json:"location" yaml:"location"`
			KeyName  string `json:"key_name" yaml:"key_name"`
		} `json:"auth_configs" yaml:"auth_configs"`
	}
	// YAML unmarshaling handles both YAML and JSON overlay documents; fall back to default Bearer on parse errors or empty lists.
	if yaml.Unmarshal([]byte(overlayContent), &overlayDoc) != nil || len(overlayDoc.AuthConfigs) == 0 {
		return ""
	}
	first := overlayDoc.AuthConfigs[0]
	authType := strings.TrimSpace(first.Type)
	location := strings.TrimSpace(first.Location)
	keyName := strings.TrimSpace(first.KeyName)
	// Use key_name only when the first scheme is a header-located apiKey with a syntactically valid header name.
	if (strings.EqualFold(authType, "apiKey") || strings.EqualFold(authType, "api_key")) &&
		strings.EqualFold(location, "header") &&
		isValidDiscoveryHeaderName(keyName) {
		return keyName
	}
	return ""
}

// isValidDiscoveryHeaderName validates an HTTP header token name (rejecting spaces, colons, control chars, and framing headers).
func isValidDiscoveryHeaderName(name string) bool {
	// Enforce non-empty bounded length before scanning token characters.
	if name == "" || len(name) > 256 {
		return false
	}
	// Block HTTP framing headers so discovery auth can never alter target Host or body framing.
	if strings.EqualFold(name, "Host") || strings.EqualFold(name, "Content-Length") || strings.EqualFold(name, "Transfer-Encoding") {
		return false
	}
	for i := 0; i < len(name); i++ {
		// Require every byte to belong to RFC 9110 tchar (rejecting spaces, colons, CR/LF/NUL, and non-ASCII bytes).
		if !isHTTPTokenByte(name[i]) {
			return false
		}
	}
	return true
}

// isHTTPTokenByte reports whether b is a valid RFC 9110 HTTP field-name token character (tchar).
func isHTTPTokenByte(b byte) bool {
	// Fast-accept ASCII alphanumeric characters.
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
		return true
	}
	// Admit the exact non-alphanumeric RFC 9110 tchar punctuation set.
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

// admitImportTarget checks either Enterprise Local Registry entitlement or Cloud publish permission + public visibility.
func (p *HybridRegistryProxy) admitImportTarget(w http.ResponseWriter, r *http.Request, enforcePublicOnCloud bool) (string, bool) {
	target := normalizedRegistryTarget(r.Header.Get(RegistryTargetHeader))
	if target == sandbox.RegistrySourceCloud {
		if !requireCloudPermission(w, r.Context(), accesscontrol.PermissionCatalogueCloudPublish) {
			return "", false
		}
		if enforcePublicOnCloud && !ensurePublicCloudImportBody(w, r) {
			return "", false
		}
		return sandbox.RegistrySourceCloud, true
	}
	if !requireLocalRegistryEntitled(w, r.Context()) {
		return "", false
	}
	return sandbox.RegistrySourceLocal, true
}

// admitImportOrMutationTarget determines whether a mutating ForwardAndInspect request targets Local or Cloud Registry.
func (p *HybridRegistryProxy) admitImportOrMutationTarget(w http.ResponseWriter, r *http.Request) (string, bool) {
	if isImportOrDiscoveryPath(r.URL.Path) {
		return p.admitImportTarget(w, r, false)
	}
	serviceID := extractIntegrationServiceID(r.URL.Path)
	if serviceID != uuid.Nil && p.lookupServiceSource(r.Context(), serviceID) == sandbox.RegistrySourceCloud {
		if !requireCloudPermission(w, r.Context(), accesscontrol.PermissionCatalogueCloudPublish) {
			return "", false
		}
		return sandbox.RegistrySourceCloud, true
	}
	if !requireLocalRegistryEntitled(w, r.Context()) {
		return "", false
	}
	return sandbox.RegistrySourceLocal, true
}

// forwardHybridServiceREST routes service-scoped and SDK REST paths to the owning Registry or Local-first with Cloud fallback.
func (p *HybridRegistryProxy) forwardHybridServiceREST(w http.ResponseWriter, r *http.Request, stripPrefix string) {
	if normalizedRegistryTarget(r.Header.Get(RegistryTargetHeader)) == sandbox.RegistrySourceCloud {
		if !requireCloudPermission(w, r.Context(), cloudPermissionForMethod(r.Method)) {
			return
		}
		w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceCloud)
		p.cloud.Forward(w, stripTargetHeader(r), stripPrefix)
		return
	}
	if !requireLocalRegistryEntitled(w, r.Context()) {
		return
	}
	serviceID := extractIntegrationServiceID(r.URL.Path)
	if serviceID != uuid.Nil && p.lookupServiceSource(r.Context(), serviceID) == sandbox.RegistrySourceCloud {
		// Enforce catalogue.cloud.publish on mutating requests against Cloud-pinned services and catalogue.cloud.read on reads.
		if !requireCloudPermission(w, r.Context(), cloudPermissionForMethod(r.Method)) {
			return
		}
		w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceCloud)
		p.cloud.Forward(w, stripTargetHeader(r), stripPrefix)
		return
	}
	// Read-only unpinned GETs try Local first and fall back to Cloud on 404 when permitted.
	if !isMutatingMethod(r.Method) {
		p.forwardHybridGETWithFallback(w, r, stripPrefix)
		return
	}
	// Package compensation deletes try Local first and fall back to Cloud on 404 when permitted.
	if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sdk-packages/") {
		p.forwardHybridGETWithFallback(w, r, stripPrefix)
		return
	}
	w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceLocal)
	p.local.Forward(w, stripTargetHeader(r), stripPrefix)
}

// cloudPermissionForMethod maps HTTP methods to catalogue.cloud.publish for mutations and catalogue.cloud.read for reads.
func cloudPermissionForMethod(method string) accesscontrol.Permission {
	// Mutating requests against Fused Cloud Registry require explicit publish permission.
	if isMutatingMethod(method) {
		return accesscontrol.PermissionCatalogueCloudPublish
	}
	return accesscontrol.PermissionCatalogueCloudRead
}

// forwardHybridGETWithFallback serves Local 2xx/non-404 responses directly and falls back to Cloud on 404 if permitted.
func (p *HybridRegistryProxy) forwardHybridGETWithFallback(w http.ResponseWriter, r *http.Request, stripPrefix string) {
	localRec := newBufferedResponseWriter()
	p.local.Forward(localRec, stripTargetHeader(r), stripPrefix)
	if localRec.status != http.StatusNotFound || !ActorHasCloudReadPermission(r.Context()) {
		localRec.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceLocal)
		localRec.flushTo(w)
		return
	}
	w.Header().Set(RegistrySourceHeader, sandbox.RegistrySourceCloud)
	p.cloud.Forward(w, stripTargetHeader(r), stripPrefix)
}

// lookupServiceSource reads the workspace's pinned Registry source ('local' or 'cloud') for serviceID.
func (p *HybridRegistryProxy) lookupServiceSource(ctx context.Context, serviceID uuid.UUID) string {
	regStore, ok := p.store.(store.WorkspaceServiceRegistryStore)
	if !ok || serviceID == uuid.Nil {
		return ""
	}
	sources, err := regStore.GetWorkspaceServiceRegistrySources(ctx, []uuid.UUID{serviceID})
	if err != nil {
		return ""
	}
	return sources[serviceID]
}

// ActorHasCloudReadPermission reports whether ctx is either a background worker or an actor holding catalogue.cloud.read.
func ActorHasCloudReadPermission(ctx context.Context) bool {
	actor, ok := accesscontrol.ActorFromContext(ctx)
	// Internal Engine background workers carry no control actor and remain authorized for already-activated Cloud services.
	if !ok {
		return true
	}
	req := accesscontrol.Requirement{
		Permission: accesscontrol.PermissionCatalogueCloudRead,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
	}
	return accesscontrol.AuthorizeAll(ctx, accesscontrol.SnapshotAuthorizer{}, req) == nil
}

// requireCloudPermission enforces a Cloud Registry workspace permission and writes a structured 403 on denial.
func requireCloudPermission(w http.ResponseWriter, ctx context.Context, permission accesscontrol.Permission) bool {
	actor, ok := accesscontrol.ActorFromContext(ctx)
	if !ok {
		writeControlAPIError(w, ctx, http.StatusUnauthorized, "authentication_required", "Authentication is required.", "Log in or provide a valid Fused credential.")
		return false
	}
	req := accesscontrol.Requirement{
		Permission: permission,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID},
	}
	accesscontrol.CaptureRequiredPermissions(ctx, []accesscontrol.Requirement{req})
	if err := accesscontrol.AuthorizeAll(ctx, accesscontrol.SnapshotAuthorizer{}, req); err != nil {
		accesscontrol.CaptureMissingPermissions(ctx, accesscontrol.MissingRequirements(err))
		accesscontrol.WriteAuthorizationError(w, err, ctx)
		return false
	}
	return true
}

// requireLocalRegistryEntitled enforces live Enterprise license entitlement before dispatching to Local Registry.
func requireLocalRegistryEntitled(w http.ResponseWriter, ctx context.Context) bool {
	if entitlement.LiveEntitlement.Load().LocalRegistryEnabled {
		return true
	}
	writeControlAPIError(w, ctx, http.StatusForbidden, "local_registry_enterprise_required", "Local Registry requires an active Enterprise license.", "Contact Fused to enable Enterprise Local Registry access on your license.")
	return false
}

// ensurePublicCloudImportBody rejects --cloud import plan/start payloads unless is_public is explicitly true.
func ensurePublicCloudImportBody(w http.ResponseWriter, r *http.Request) bool {
	body, ok := readBoundedProxyBody(w, r, maxHybridImportBodyBytes, "invalid_import_request", "The import request body could not be read.")
	if !ok {
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var payload struct {
		IsPublic *bool `json:"is_public"`
	}
	// Require explicit is_public=true so private internal specs are never uploaded to Fused Cloud via --cloud.
	if json.Unmarshal(body, &payload) != nil || payload.IsPublic == nil || !*payload.IsPublic {
		writeControlAPIError(w, r.Context(), http.StatusBadRequest, "cloud_import_requires_public", "Publishing to Fused Cloud Registry with --cloud requires public visibility (--public).", "Omit --cloud to keep internal specifications in your Local Registry, or pass --public to publish publicly.")
		return false
	}
	return true
}

// readBoundedProxyBody reads r.Body up to maxBytes, returning HTTP 413 on overflow and HTTP 400 on read failure.
func readBoundedProxyBody(w http.ResponseWriter, r *http.Request, maxBytes int64, badRequestCode, badRequestMsg string) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		// Reject oversized payloads explicitly with 413 instead of buffering arbitrary request bodies in memory.
		if errors.As(err, &maxErr) {
			writeControlAPIError(w, r.Context(), http.StatusRequestEntityTooLarge, "request_body_too_large", "The request body exceeds the allowed size limit.", "Reduce the payload size and retry.")
			return nil, false
		}
		writeControlAPIError(w, r.Context(), http.StatusBadRequest, badRequestCode, badRequestMsg, "Send a valid JSON payload.")
		return nil, false
	}
	return body, true
}

// graphqlResponseIsMiss reports whether a 200 GraphQL response contains no Errors and only null or empty root results.
func graphqlResponseIsMiss(body []byte) bool {
	var envelope struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []json.RawMessage          `json:"errors"`
	}
	// Responses with GraphQL errors or missing data envelopes are authoritative and never fall back.
	if json.Unmarshal(body, &envelope) != nil || len(envelope.Errors) > 0 || len(envelope.Data) == 0 {
		return false
	}
	checked := 0
	for field, raw := range envelope.Data {
		if field == "__typename" {
			continue
		}
		checked++
		if !jsonValueIsEmpty(raw) {
			return false
		}
	}
	return checked > 0
}

// jsonValueIsEmpty recognizes null, empty string, empty array, and empty pagination objects (items:[] or data:[]).
func jsonValueIsEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`)) || bytes.Equal(trimmed, []byte("[]")) {
		return true
	}
	var page struct {
		Items *[]json.RawMessage `json:"items"`
		Data  *[]json.RawMessage `json:"data"`
	}
	// Paged GraphQL responses use {"items":[]} or {"data":[],"total":0} when no records match.
	if trimmed[0] == '{' && json.Unmarshal(trimmed, &page) == nil {
		if (page.Items != nil && len(*page.Items) == 0) || (page.Data != nil && len(*page.Data) == 0) {
			return true
		}
	}
	return false
}

// isCloudOnlyProxyPath identifies account, billing, lead, and credit routes owned exclusively by Fused Cloud Registry.
func isCloudOnlyProxyPath(path string) bool {
	return path == "/account" || strings.HasPrefix(path, "/account/") ||
		path == "/leads" || path == "/credits" || strings.HasPrefix(path, "/credits/")
}

// isImportOrDiscoveryPath identifies specification import and discovery session routes.
func isImportOrDiscoveryPath(path string) bool {
	return path == "/integrations/preview_openapi" ||
		strings.HasPrefix(path, "/integrations/import/") ||
		path == "/integrations/start" ||
		path == "/integrations/sessions/active" ||
		strings.HasPrefix(path, "/integrations/session/")
}

// extractIntegrationServiceID parses the UUID segment from /integrations/{service_id}(/...).
func extractIntegrationServiceID(path string) uuid.UUID {
	if !strings.HasPrefix(path, "/integrations/") {
		return uuid.Nil
	}
	rest := strings.TrimPrefix(path, "/integrations/")
	segment, _, _ := strings.Cut(rest, "/")
	id, err := uuid.Parse(segment)
	if err != nil {
		return uuid.Nil
	}
	return id
}

// normalizedRegistryTarget canonicalizes X-Fused-Registry-Target header values to 'local', 'cloud', or ”.
func normalizedRegistryTarget(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case sandbox.RegistrySourceLocal:
		return sandbox.RegistrySourceLocal
	case sandbox.RegistrySourceCloud:
		return sandbox.RegistrySourceCloud
	default:
		return ""
	}
}

// stripTargetHeader clones r without Engine-local routing headers before forwarding upstream.
func stripTargetHeader(r *http.Request) *http.Request {
	cloned := r.Clone(r.Context())
	cloned.Header = r.Header.Clone()
	cloned.Header.Del(RegistryTargetHeader)
	return cloned
}

// cloneRequestWithBody creates an independent replayable HTTP request with a fresh body reader.
func cloneRequestWithBody(r *http.Request, body []byte) *http.Request {
	cloned := r.Clone(r.Context())
	cloned.Header = r.Header.Clone()
	cloned.Body = io.NopCloser(bytes.NewReader(body))
	cloned.ContentLength = int64(len(body))
	return cloned
}
