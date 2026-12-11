package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Usefused/engine/internal/engine/agentgateway"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/agentcard"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

var registeredAgentClient = agentgateway.NewClient()

// agentGateway shares live authorization and Engine-owned credential resolution across runtime adapters.
func (s *EngineGRPCServer) agentGateway() *agentgateway.Gateway {
	return &agentgateway.Gateway{Repository: agentRepository(s.store), Client: registeredAgentClient, Secret: s.agentUpstreamSecret}
}

// agentUpstreamSecret resolves only the bucket and secret reference captured in the reviewed deployment.
func (s *EngineGRPCServer) agentUpstreamSecret(ctx context.Context, target models.AgentRegistration) (string, error) {
	ref, err := agentcard.OriginSecretReference(target.Upstream.SecretRef)
	// Agent cards use both secret and secrets spellings; the shared resolver consumes their canonical secret reference.
	if err != nil {
		return "", err
	}
	return sandbox.NewSecretResolver(s.store, s.masterKey).GetWebhookSecret(ctx, target.AccountID, target.Upstream.BucketID, ref.String())
}

// appAgentCaller retains the app family as principal and the immutable version as task ownership scope.
func appAgentCaller(identity auth.RuntimeIdentity) models.AgentCaller {
	return models.AgentCaller{Kind: "app", ID: identity.AppFamilyID, AppID: identity.AppID, AccountID: identity.AccountID}
}

// AttachedAgents filters admitted app aliases through current grants, token restrictions, and deployment bindings.
func (s *EngineGRPCServer) AttachedAgents(ctx context.Context, identity auth.RuntimeIdentity) ([]models.AgentBinding, error) {
	// Only the supported existing consumer kinds may use registered-agent attachments.
	if identity.Kind != store.AppKindSDK && identity.Kind != store.AppKindMCP {
		return nil, store.ErrAgentUnavailable
	}
	repository := agentRepository(s.store)
	// Old stores do not fabricate agent authority for preexisting apps.
	if repository == nil {
		return nil, nil
	}
	bindings, err := repository.ReadBindings(ctx, identity.AccountID, identity.AppID)
	// Publication state must be readable before any private description is exposed.
	if err != nil {
		return nil, err
	}
	allowed := make([]models.AgentBinding, 0, len(bindings))
	for _, binding := range bindings {
		// Credential scope narrows the selected whole agent, never its descriptive skills.
		if !identity.AllowsOperation("agent:" + binding.Alias) {
			continue
		}
		_, err := s.agentGateway().Authorize(ctx, appAgentCaller(identity), binding.AgentID, binding.BindingHash)
		// Revoked or changed destinations disappear from discovery as well as execution.
		if err == nil {
			allowed = append(allowed, binding)
		}
	}
	return allowed, nil
}

// ExecuteAttachedAgent dispatches one admitted alias and finite A2A method under the app's own identity.
func (s *EngineGRPCServer) ExecuteAttachedAgent(ctx context.Context, identity auth.RuntimeIdentity, operation string, input json.RawMessage) (json.RawMessage, error) {
	parts := strings.Split(operation, ":")
	// Caller input cannot select arbitrary URLs or substitute a registered caller agent.
	if len(parts) != 3 || parts[0] != "agent" || !agentcard.AliasPattern.MatchString(parts[1]) || !identity.AllowsOperation("agent:"+parts[1]) {
		return nil, store.ErrAgentUnavailable
	}
	bindings, err := s.AttachedAgents(ctx, identity)
	// Failure to load exact app scope never falls back to a workspace agent lookup.
	if err != nil {
		return nil, err
	}
	for _, binding := range bindings {
		// Only an alias belonging to this published app version may choose a destination.
		if binding.Alias == parts[1] {
			return s.agentGateway().Invoke(ctx, appAgentCaller(identity), binding.AgentID, binding.BindingHash, parts[2], input)
		}
	}
	return nil, store.ErrAgentUnavailable
}

// tryAgentRun keeps SDK agent communication on the existing authenticated app execution endpoint.
func (s *EngineGRPCServer) tryAgentRun(w http.ResponseWriter, r *http.Request, identity auth.RuntimeIdentity, decoded restExecutionRequest) bool {
	// Ordinary service and hosted-app operations retain their established dispatcher.
	if !strings.HasPrefix(decoded.Operation, "agent:") {
		return false
	}
	// Agent requests do not accept provider selectors, pagination, or routing overrides.
	if decoded.Selector != nil || decoded.Pagination != nil {
		writeAgentError(w, 400, "agent calls do not accept provider routing controls")
		return true
	}
	result, err := s.ExecuteAttachedAgent(r.Context(), identity, decoded.Operation, decoded.Input)
	// Permission failures remain generic; transport uncertainty is preserved to prevent duplicate work.
	if err != nil {
		writeAgentRuntimeError(w, err)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(result)
	return true
}

// MountAgentRuntimeRoutes attaches deployment-token A2A and permission-filtered discovery separately from controls.
func MountAgentRuntimeRoutes(r chi.Router, s *EngineGRPCServer, publicURL string) {
	// The configured public origin is authoritative; caller Host headers cannot rewrite advertised routes.
	handler := s.directAgentHandler(strings.TrimRight(publicURL, "/"))
	r.Get("/v1/agents/discover", handler)
	r.Get("/v1/agents/{agent_id}/card", handler)
	r.Post("/a2a/{agent_id}/message:send", handler)
	r.Get("/a2a/{agent_id}/tasks/{task_id}", handler)
	r.Post("/a2a/{agent_id}/tasks/{task_id}:cancel", handler)
	r.Get("/v1/apps/{app_id}/agents", s.appAgentDiscovery)
}

// directAgentHandler authenticates a registered deployment without wrapping it in an app family.
func (s *EngineGRPCServer) directAgentHandler(publicURL string) http.HandlerFunc {
	// Every request reloads token lifecycle and grants so cached discovery never bypasses revocation.
	return func(w http.ResponseWriter, r *http.Request) {
		repository := agentRepository(s.store)
		token, err := restBearerToken(r)
		// Distinct token prefixes prevent accepting control or app credentials as a direct agent identity.
		if err != nil || !strings.HasPrefix(token, "fused_agent_") || repository == nil {
			writeAgentError(w, 401, "a registered agent token is required")
			return
		}
		caller, err := repository.Authenticate(r.Context(), auth.HashToken(token))
		// Claimed names, cards, and headers never establish the caller identity.
		if err != nil {
			writeAgentError(w, 401, "agent authentication failed")
			return
		}
		// Discovery has no arbitrary target selector and returns only the caller's effective grants.
		if r.URL.Path == "/v1/agents/discover" {
			s.discoverDirectAgents(w, r, caller, publicURL)
			return
		}
		id, err := uuid.Parse(chi.URLParam(r, "agent_id"))
		// Invalid and unavailable target identities receive the same non-enumerating denial.
		if err != nil {
			writeAgentRuntimeError(w, store.ErrAgentUnavailable)
			return
		}
		// Card lookup uses the same live policy as message dispatch.
		if strings.HasSuffix(r.URL.Path, "/card") {
			target, err := s.agentGateway().Authorize(r.Context(), caller, id, "")
			// Card possession conveys no authority when the current grant is absent.
			if err != nil {
				writeAgentRuntimeError(w, err)
				return
			}
			card, err := agentcard.GatewayCard(target, publicURL)
			// Corrupt card projections cannot expose the original origin as a fallback.
			if err != nil {
				writeAgentRuntimeError(w, err)
				return
			}
			writeAgentResult(w, json.RawMessage(card), nil)
			return
		}
		// This gateway advertises only A2A 1.0 and cannot reinterpret another binding's messages.
		if version := r.Header.Get("A2A-Version"); version != "" && version != "1.0" {
			writeAgentError(w, 400, "A2A-Version must be 1.0")
			return
		}
		method := "sendMessage"
		var input json.RawMessage
		// Task routes derive their operation from the server-owned route, never a caller-provided URL.
		if taskID := chi.URLParam(r, "task_id"); taskID != "" {
			method = "getTask"
			// The only mounted task POST is the explicit cancellation route.
			if r.Method == http.MethodPost {
				method = "cancelTask"
			}
			input, _ = json.Marshal(map[string]string{"id": taskID})
		} else {
			input, err = io.ReadAll(http.MaxBytesReader(w, r.Body, agentcard.MaxCardBytes))
			// Oversized requests are rejected before JSON decoding or upstream dispatch.
			if err != nil {
				writeAgentRuntimeError(w, agentgateway.ErrInvalidMessage)
				return
			}
		}
		result, err := s.agentGateway().Invoke(r.Context(), caller, id, "", method, input)
		// Denial and upstream uncertainty are different outcomes for safe client behavior.
		if err != nil {
			writeAgentRuntimeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/a2a+json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(result)
	}
}

// discoverDirectAgents filters before search and totals so private targets cannot leak through catalogue metadata.
func (s *EngineGRPCServer) discoverDirectAgents(w http.ResponseWriter, r *http.Request, caller models.AgentCaller, publicURL string) {
	values, err := agentRepository(s.store).List(r.Context(), caller.AccountID)
	// Storage failures are explicit rather than being presented as an empty permission set.
	if err != nil {
		writeAgentRuntimeError(w, err)
		return
	}
	results := make([]map[string]any, 0)
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("query")))
	for _, value := range values {
		_, err := s.agentGateway().Authorize(r.Context(), caller, value.ID, "")
		// Filtering precedes any matching or metadata projection.
		if err != nil {
			continue
		}
		card, err := agentcard.Decode(value.Card)
		// Invalid retained metadata cannot become a callable discovery entry.
		if err != nil {
			continue
		}
		// Purpose search is limited to the already authorized card.
		searchable, _ := json.Marshal([]any{card.Name, card.Description, card.Skills})
		if query != "" && !strings.Contains(strings.ToLower(string(searchable)), query) {
			continue
		}
		results = append(results, map[string]any{"id": value.ID, "name": value.Name, "environment": value.Environment, "description": card.Description, "skills": card.Skills, "card_url": publicURL + "/v1/agents/" + value.ID.String() + "/card", "a2a_url": publicURL + "/a2a/" + value.ID.String()})
	}
	writeAgentResult(w, map[string]any{"agents": results, "next_cursor": nil}, nil)
}

// appAgentDiscovery uses the normal app token and exact version rather than inheriting an agent's grant.
func (s *EngineGRPCServer) appAgentDiscovery(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "app_id"))
	token, tokenErr := restBearerToken(r)
	// A supplied app ID selects a scope to validate; it is never trusted as proof of identity.
	if err != nil || tokenErr != nil || s.tokenValidator == nil {
		writeAgentError(w, 401, "app authentication required")
		return
	}
	identity, err := s.tokenValidator.Validate(r.Context(), id, token)
	// Only the token-bound immutable version may disclose agent attachments.
	if err != nil || identity.AppID != id {
		writeAgentError(w, 401, "app authentication failed")
		return
	}
	values, err := s.AttachedAgents(r.Context(), identity)
	writeAgentResult(w, map[string]any{"agents": values}, err)
}

// writeAgentRuntimeError keeps denied private targets indistinguishable while preserving invalid input and uncertainty.
func writeAgentRuntimeError(w http.ResponseWriter, err error) {
	status, code, message := http.StatusBadGateway, "UNAVAILABLE", agentgateway.ErrUpstream.Error()
	// Permission denials disclose neither target existence nor private grant details.
	if errors.Is(err, store.ErrAgentUnavailable) {
		status, code, message = 403, "PERMISSION_DENIED", store.ErrAgentUnavailable.Error()
	}
	// Invalid protocol input is safe for the caller to correct before any side effect.
	if errors.Is(err, agentgateway.ErrInvalidMessage) {
		status, code, message = 400, "INVALID_ARGUMENT", err.Error()
	}
	// Saturation occurs before upstream dispatch and can be retried without duplicating agent work.
	if errors.Is(err, agentgateway.ErrCapacity) {
		status, code, message = 429, "RESOURCE_EXHAUSTED", err.Error()
	}
	w.Header().Set("Content-Type", "application/a2a+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "status": code, "message": message}})
}
