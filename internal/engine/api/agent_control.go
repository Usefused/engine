package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/agentcard"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// AgentWriteRequest keeps publisher metadata and reviewed deployment/grant intent distinct.
type AgentWriteRequest struct {
	Name                string                   `json:"name"`
	Environment         string                   `json:"environment"`
	Owner               string                   `json:"owner"`
	Card                json.RawMessage          `json:"card"`
	SourceURL           string                   `json:"source_url,omitempty"`
	Upstream            *models.AgentUpstream    `json:"upstream,omitempty"`
	RequiresAgents      *[]models.AgentReference `json:"requires_agents,omitempty"`
	Status              string                   `json:"status,omitempty"`
	ExpectedRevision    int64                    `json:"expected_revision,omitempty"`
	AcceptBindingChange bool                     `json:"accept_binding_change,omitempty"`
}

// agentRepository exposes live storage only when the configured Engine supports this feature.
func agentRepository(s store.Store) store.AgentRepository {
	provider, ok := s.(store.AgentStore)
	// Test and older stores fail closed rather than activating an ephemeral registry.
	if !ok {
		return nil
	}
	return provider.Agents()
}

// MountAgentControlRoutes gives the console and CLI the same registration and access-management contract.
func MountAgentControlRoutes(r chi.Router, s store.Store) {
	handler := AgentControlHandler(s)
	r.Get("/agents", handler)
	r.Post("/agents", handler)
	r.Get("/agents/{agent_id}", handler)
	r.Put("/agents/{agent_id}", handler)
	r.Get("/agents/{agent_id}/history", handler)
	r.Get("/agents/{agent_id}/grants", handler)
	r.Put("/agents/{agent_id}/grants", handler)
	r.Post("/agents/{agent_id}/tokens", handler)
	r.Get("/agents/{agent_id}/tokens", handler)
	r.Delete("/agents/{agent_id}/tokens/{token_id}", handler)
}

// AgentControlHandler enforces management credentials even when mounted outside the production middleware.
func AgentControlHandler(s store.Store) http.HandlerFunc {
	// Each request resolves its actor from middleware, never from a card or request body.
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := accesscontrol.ActorFromContext(r.Context())
		// Runtime agent and app credentials cannot mutate registrations or grant themselves access.
		if !ok || (actor.Kind != accesscontrol.SubjectUser && actor.Kind != accesscontrol.SubjectBootstrap) {
			accesscontrol.WriteAuthorizationError(w, accesscontrol.ErrAuthenticationRequired)
			return
		}
		permission := accesscontrol.PermissionAgentRead
		// Management writes and caller approval are separate workspace permissions.
		if r.Method != http.MethodGet {
			permission = accesscontrol.PermissionAgentManage
		}
		// Grant writes always require explicit access-management authority.
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/grants") {
			permission = accesscontrol.PermissionAccessManage
		}
		err := accesscontrol.AuthorizeAll(r.Context(), accesscontrol.SnapshotAuthorizer{}, accesscontrol.Requirement{Permission: permission, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceWorkspace, ID: actor.WorkspaceID}})
		// Direct handler access must uphold the same policy as the shared route table.
		if err != nil {
			accesscontrol.WriteAuthorizationError(w, err)
			return
		}
		repository := agentRepository(s)
		// Unsupported database versions cannot accept registrations without persistence.
		if repository == nil {
			writeAgentError(w, http.StatusServiceUnavailable, "agent registry unavailable")
			return
		}
		id := uuid.Nil
		// A path identity is mandatory for updates and cannot be inferred from a card's name.
		if raw := chi.URLParam(r, "agent_id"); raw != "" {
			id, err = uuid.Parse(raw)
			// Invalid path identities cannot fall back to collection-level actions.
			if err != nil {
				writeAgentError(w, 400, "invalid agent ID")
				return
			}
		}
		handleAgentControl(w, r, actor, repository, id)
	}
}

// handleAgentControl dispatches a finite set of authenticated management operations.
func handleAgentControl(w http.ResponseWriter, r *http.Request, actor accesscontrol.Actor, repository store.AgentRepository, id uuid.UUID) {
	// Collection and item routes never share an implicit upsert operation.
	switch {
	case r.Method == http.MethodGet && id == uuid.Nil:
		values, err := repository.List(r.Context(), actor.AccountID)
		writeAgentResult(w, values, err)
	// Revision inspection is scoped to the exact selected deployment.
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/history"):
		values, err := repository.History(r.Context(), actor.AccountID, id)
		writeAgentResult(w, values, err)
	// Incoming and outgoing access views read the same relationship graph.
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/grants"):
		values, err := repository.Grants(r.Context(), actor.AccountID, id)
		writeAgentResult(w, values, err)
	// Token metadata supports rotation without exposing credential material after issuance.
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/tokens"):
		values, err := repository.Tokens(r.Context(), actor.AccountID, id)
		writeAgentResult(w, values, err)
	// Item reads disclose only records from the authenticated account.
	case r.Method == http.MethodGet:
		value, err := repository.Get(r.Context(), actor.AccountID, id)
		writeAgentResult(w, value, err)
	// The already-checked access-manager permission owns directed grant mutation.
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/grants"):
		var grant models.AgentGrant
		// Unknown fields cannot introduce a second caller identity or target override.
		if !decodeAgentBody(w, r, &grant) {
			return
		}
		grant.TargetID = id
		err := repository.SetGrant(r.Context(), actor.AccountID, grant, actor.SubjectID)
		writeAgentResult(w, grant, err)
	// Deployment tokens are independently revocable credentials, not registration metadata.
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tokens"):
		issueAgentToken(w, r, actor, repository, id)
	// Deletion is limited to one credential; registrations retain their audit history.
	case r.Method == http.MethodDelete:
		tokenID, err := uuid.Parse(chi.URLParam(r, "token_id"))
		// Token revocation cannot expand to all credentials through an omitted or malformed selector.
		if err != nil {
			writeAgentError(w, 400, "invalid token ID")
			return
		}
		err = repository.RevokeToken(r.Context(), actor.AccountID, id, tokenID)
		writeAgentResult(w, map[string]bool{"revoked": true}, err)
	// The remaining mounted mutations are create and optimistic update.
	default:
		saveAgentRegistration(w, r, actor, repository, id)
	}
}

// saveAgentRegistration preserves unspecified update fields and reviews routing changes explicitly.
func saveAgentRegistration(w http.ResponseWriter, r *http.Request, actor accesscontrol.Actor, repository store.AgentRepository, id uuid.UUID) {
	var request AgentWriteRequest
	// Request decoding completes before any registration or credential state is touched.
	if !decodeAgentBody(w, r, &request) {
		return
	}
	value := models.AgentRegistration{AccountID: actor.AccountID, Name: request.Name, Environment: request.Environment, Owner: request.Owner, Status: "active", RequiresAgents: []models.AgentReference{}}
	previousHash := ""
	// Update has optimistic concurrency; a missing record cannot turn into a new identity.
	if id != uuid.Nil {
		previous, err := repository.Get(r.Context(), actor.AccountID, id)
		// Stale clients must reload before overwriting a newer card or lifecycle decision.
		if err != nil || request.ExpectedRevision <= 0 || previous.Revision != request.ExpectedRevision {
			writeAgentError(w, 409, store.ErrAgentConflict.Error())
			return
		}
		value = previous
		previousHash = previous.BindingHash
	}
	// Creation inherits an accountable owner label from the authenticated management actor.
	if value.Owner == "" {
		value.Owner = actor.SubjectID.String()
	}
	// Supplied metadata changes only the named fields, so a card refresh retains operational settings.
	if request.Name != "" {
		value.Name = request.Name
	}
	// Omitted deployment context must preserve the existing environment.
	if request.Environment != "" {
		value.Environment = request.Environment
	}
	// Ownership labels change only when explicitly supplied.
	if request.Owner != "" {
		value.Owner = request.Owner
	}
	// Card refreshes do not implicitly re-enable a disabled deployment.
	if request.Status != "" {
		value.Status = request.Status
	}
	// Lifecycle-only changes preserve the retained publisher document.
	if len(request.Card) > 0 {
		value.Card = request.Card
		// A newly uploaded local card must not retain a prior remote URL as its provenance.
		value.SourceURL = request.SourceURL
	}
	// Remote provenance is recorded independently from the invocation endpoint.
	if request.SourceURL != "" {
		value.SourceURL = request.SourceURL
	}
	// Only an explicit connection block replaces reviewed routing and authentication.
	if request.Upstream != nil {
		value.Upstream = *request.Upstream
	}
	// Requirement edits never write the independently approved grant graph.
	if request.RequiresAgents != nil {
		value.RequiresAgents = *request.RequiresAgents
	}
	// Management validation happens before the repository repeats its persistence invariants.
	if err := agentcard.ValidateRegistration(&value); err != nil {
		writeAgentError(w, 400, err.Error())
		return
	}
	// Selecting an upstream credential delegates its use and therefore requires authority over that bucket.
	if request.Upstream != nil && value.Upstream.BucketID != uuid.Nil {
		err := accesscontrol.AuthorizeAll(r.Context(), accesscontrol.SnapshotAuthorizer{}, accesscontrol.Requirement{Permission: accesscontrol.PermissionBucketUse, Resource: accesscontrol.ResourceRef{Type: accesscontrol.ResourceBucket, ID: value.Upstream.BucketID}})
		// A failed bucket delegation check must stop before the registration commits.
		if err != nil {
			accesscontrol.WriteAuthorizationError(w, err)
			return
		}
	}
	// Caller grants cannot silently move to another endpoint or credential binding after a card refresh.
	if previousHash != "" && previousHash != value.BindingHash && !request.AcceptBindingChange {
		writeAgentError(w, 409, "deployment binding changed; review it and set accept_binding_change")
		return
	}
	value, err := repository.Save(r.Context(), value, request.ExpectedRevision, actor.SubjectID)
	// A successful revision is the only source of the ETag used by subsequent update reviews.
	if err == nil {
		w.Header().Set("ETag", strconv.Quote(strconv.FormatInt(value.Revision, 10)))
	}
	writeAgentResult(w, value, err)
}

// issueAgentToken returns a random runtime credential exactly once and stores only its verifier.
func issueAgentToken(w http.ResponseWriter, r *http.Request, actor accesscontrol.Actor, repository store.AgentRepository, id uuid.UUID) {
	var request struct {
		Name      string    `json:"name"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	// Issuance accepts no caller-chosen token bytes or substitute agent identity.
	if !decodeAgentBody(w, r, &request) {
		return
	}
	// Finite default lifetime makes forgotten deployment credentials expire naturally.
	if request.ExpiresAt.IsZero() {
		request.ExpiresAt = time.Now().Add(90 * 24 * time.Hour)
	}
	// Long-lived or already expired credentials must be corrected before issuance.
	if strings.TrimSpace(request.Name) == "" || !request.ExpiresAt.After(time.Now()) || request.ExpiresAt.After(time.Now().Add(366*24*time.Hour)) {
		writeAgentError(w, 400, "token requires a name and an expiry within one year")
		return
	}
	random := make([]byte, 32)
	// Entropy failure must not result in predictable credentials.
	if _, err := rand.Read(random); err != nil {
		writeAgentError(w, 503, "credential issuance unavailable")
		return
	}
	token := "fused_agent_" + base64.RawURLEncoding.EncodeToString(random)
	metadata := models.AgentTokenMetadata{ID: uuid.New(), AgentID: id, Name: request.Name, ExpiresAt: request.ExpiresAt}
	err := repository.IssueToken(r.Context(), actor.AccountID, metadata, auth.HashToken(token))
	// Only a durably issued verifier permits disclosure of the matching runtime token.
	if err != nil {
		writeAgentResult(w, nil, err)
		return
	}
	writeAgentResult(w, map[string]any{"token": token, "metadata": metadata}, nil)
}

// decodeAgentBody accepts one bounded JSON document with an explicit management schema.
func decodeAgentBody(w http.ResponseWriter, r *http.Request, target any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	// Duplicate JSON members and excessive nesting cannot redefine a reviewed management action.
	if err != nil {
		writeAgentError(w, 400, "invalid agent request")
		return false
	}
	// The schema-sized validator accommodates a card plus its separate registration envelope.
	if _, err := canonicaljson.CanonicalizeSchema(raw); err != nil {
		writeAgentError(w, 400, "invalid agent request")
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	// Extra documents and unknown fields cannot change the meaning of a reviewed mutation.
	if err := decoder.Decode(target); err != nil {
		writeAgentError(w, 400, "invalid agent request")
		return false
	}
	// A trailing JSON value must not be interpreted differently by a proxy or another client.
	if decoder.Decode(new(any)) != io.EOF {
		writeAgentError(w, 400, "expected one JSON document")
		return false
	}
	return true
}

// writeAgentResult sanitizes storage errors and forbids caching private cards or issued credentials.
func writeAgentResult(w http.ResponseWriter, value any, err error) {
	// Persistence failures cannot produce success-shaped receipts or expose database details.
	if err != nil {
		status := http.StatusInternalServerError
		message := "agent registry operation failed"
		// Missing objects and denied principals intentionally share a generic response.
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrAgentUnavailable) {
			status = 403
			message = store.ErrAgentUnavailable.Error()
		}
		// Concurrency conflicts are safe to expose because the authenticated manager needs to re-review.
		if errors.Is(err, store.ErrAgentConflict) {
			status = 409
			message = err.Error()
		}
		writeAgentError(w, status, message)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(value)
}

// writeAgentError exposes bounded protocol errors while keeping credentials and origin details private.
func writeAgentError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "message": message}})
}
