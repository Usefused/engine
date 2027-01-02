package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/agentbundle"
	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/google/uuid"
)

// TestAgentProxyReplacesCredentials ensures browser authority never reaches model-facing processes.
func TestAgentProxyReplacesCredentials(t *testing.T) {
	actor := accesscontrol.Actor{WorkspaceID: uuid.New(), SubjectID: uuid.New(), Kind: accesscontrol.SubjectUser}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cookies, bootstrap credentials and request paths cannot be borrowed by the child.
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-API-Key") != "" || r.URL.Path != "/sessions" {
			t.Error("browser authority forwarded")
		}
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		if len(parts) != 3 {
			t.Error("missing agent identity")
			w.WriteHeader(401)
			return
		} // Require a signed actor token.
		payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]any
		_ = json.Unmarshal(payload, &claims)
		if claims["workspace_id"] != actor.WorkspaceID.String() || claims["aud"] != "fused-agent" {
			t.Error("identity scope missing")
		} // Session scope must survive proxying.
		w.Header().Set("Set-Cookie", "bad=cookie")
		io.WriteString(w, `{"id":"session"}`)
	}))
	defer upstream.Close()
	request := httptest.NewRequest("POST", "/agent/sessions", strings.NewReader(`{}`))
	request.Header.Set("Cookie", "session=private")
	request.Header.Set("X-API-Key", "private")
	request.Header.Set("Authorization", "Bearer browser-private")
	response := httptest.NewRecorder()
	serveFusedAgent(response, request, upstream.URL, nil, "test-only-identity-key")
	if response.Code != 401 {
		t.Fatal("anonymous agent access allowed")
	} // Defence in depth is independent of router middleware.
	request = request.WithContext(accesscontrol.ContextWithActor(request.Context(), actor))
	response = httptest.NewRecorder()
	serveFusedAgent(response, request, upstream.URL, nil, "test-only-identity-key")
	if response.Code != 200 || response.Header().Get("Set-Cookie") != "" {
		t.Fatalf("unexpected proxy result %d", response.Code)
	} // Child cookies cannot establish browser authority.
}

// TestAgentIdentitySeparatesActorsAndWorkspaces prevents guessed session IDs from crossing ownership boundaries.
func TestAgentIdentitySeparatesActorsAndWorkspaces(t *testing.T) {
	actor := accesscontrol.Actor{WorkspaceID: uuid.New(), SubjectID: uuid.New(), Kind: accesscontrol.SubjectUser}
	now := time.Now()
	first := fusedAgentIdentity(actor, "key", now)
	actor.SubjectID = uuid.New()
	if first == fusedAgentIdentity(actor, "key", now) {
		t.Fatal("actor identities collide")
	} // Subject identity is stable but not shared.
	actor.WorkspaceID = uuid.New()
	if first == fusedAgentIdentity(actor, "key", now) {
		t.Fatal("workspace identities collide")
	} // Workspace ownership is part of identity.
}

// TestAgentDefaultsToRegistry keeps custom model gateways from accidentally receiving the license key.
func TestAgentDefaultsToRegistry(t *testing.T) {
	engine := config.EngineConfig{RegistryEndpoint: "https://registry.example/graphql", LicenseKey: "license-only"}
	options, err := fusedAgentOptions(engine, "identity")
	// Production's GraphQL endpoint must resolve to the licensed REST gateway.
	if err != nil || options.GatewayURL != "https://registry.example/agent/v1" || options.GatewayKey != "license-only" {
		t.Fatalf("Registry default: %#v %v", options, err)
	}
	engine.AI.Gateway = config.AgentGatewayConfig{BaseURL: "https://model.example/v1", Model: "custom", APIKeyEnv: "FUSED_TEST_MODEL_KEY"}
	t.Setenv("FUSED_TEST_MODEL_KEY", "custom-key")
	options, err = fusedAgentOptions(engine, "identity")
	if err != nil || options.GatewayKey != "custom-key" || options.RegistryGateway != "false" {
		t.Fatalf("custom provider inherited license: %v", err)
	} // Custom mode selects exactly its own credential.
}

// TestAgentRegistryGatewayPaths covers Cloud Registry (/api/ai/v1) and Enterprise Local Registry (/agent/v1) targets.
func TestAgentRegistryGatewayPaths(t *testing.T) {
	for _, test := range []struct {
		name    string
		engine  config.EngineConfig
		gateway string
	}{
		{"cloud default", config.EngineConfig{LicenseKey: "test-license"}, "https://registry.usefused.com/api/ai/v1"},
		{"cloud legacy graphql", config.EngineConfig{RegistryEndpoint: "https://registry.usefused.com/graphql", LicenseKey: "test-license"}, "https://registry.usefused.com/api/ai/v1"},
		{"cloud custom override", config.EngineConfig{CloudRegistryEndpoint: "https://staging-registry.example/graphql", LicenseKey: "test-license"}, "https://staging-registry.example/api/ai/v1"},
		{"local graphql slash", config.EngineConfig{RegistryEndpoint: "https://registry.example/graphql/", LicenseKey: "test-license"}, "https://registry.example/agent/v1"},
		{"local bare", config.EngineConfig{RegistryEndpoint: "https://registry.example", LicenseKey: "test-license"}, "https://registry.example/agent/v1"},
		{"local trailing slash", config.EngineConfig{RegistryEndpoint: "https://registry.example/", LicenseKey: "test-license"}, "https://registry.example/agent/v1"},
		{"local prefix graphql", config.EngineConfig{RegistryEndpoint: "https://registry.example/api/graphql/", LicenseKey: "test-license"}, "https://registry.example/api/agent/v1"},
		{"local prefix slash", config.EngineConfig{RegistryEndpoint: "https://registry.example/api/", LicenseKey: "test-license"}, "https://registry.example/api/agent/v1"},
		{"local loopback", config.EngineConfig{RegistryEndpoint: "http://127.0.0.1:9000/graphql", LicenseKey: "test-license"}, "http://127.0.0.1:9000/agent/v1"},
	} {
		// Each endpoint shape must preserve its origin, deployment prefix, and Cloud vs Local route path.
		t.Run(test.name, func(t *testing.T) {
			options, err := fusedAgentOptions(test.engine, "identity")
			// Incorrect normalization sends completions to an unregistered Registry route.
			if err != nil || options.GatewayURL != test.gateway {
				t.Fatalf("gateway = %q, want %q; error: %v", options.GatewayURL, test.gateway, err)
			}
		})
	}
}

// TestHostedAgentModelSelection keeps model selection independent of the licensed gateway transport.
func TestHostedAgentModelSelection(t *testing.T) {
	engine := config.EngineConfig{LicenseKey: "test-license"}
	options, err := fusedAgentOptions(engine, "identity")
	// Omitted models must follow the centrally priced Fused agent alias.
	if err != nil || options.Model != "fused-agent" || options.RegistryGateway != "true" {
		t.Fatalf("default model = %q, error = %v", options.Model, err)
	}
	t.Setenv("FUSED_AGENT_MODEL", "deepseek/deepseek-flash")
	t.Setenv("FUSED_AGENT_GATEWAY_URL", "")
	t.Setenv("FUSED_AGENT_ENABLED", "true")
	engine.AI, err = config.ResolveAgentConfig(engine.AI)
	// A hosted model override must not require a second set of provider credentials.
	if err != nil {
		t.Fatal(err)
	}
	options, err = fusedAgentOptions(engine, "identity")
	// Provider-qualified IDs stay intact while the licensed route and credential remain fixed.
	if err != nil || options.Model != "deepseek/deepseek-flash" || options.RegistryGateway != "true" ||
		options.GatewayURL != "https://registry.usefused.com/api/ai/v1" || options.GatewayKey != engine.LicenseKey {
		t.Fatalf("hosted override model = %q, error = %v", options.Model, err)
	}
	engine.AI.Gateway = config.AgentGatewayConfig{BaseURL: "https://custom.example/v1", APIKeyEnv: "FUSED_TEST_MODEL_KEY"}
	t.Setenv("FUSED_TEST_MODEL_KEY", "custom-key")
	// The hosted alias must never make an incomplete custom gateway look valid.
	if _, err := fusedAgentOptions(engine, "identity"); err == nil {
		t.Fatal("accepted a custom gateway without a model")
	}
}

// TestAgentProxyEndToEndWithEmbeddedManager verifies serveFusedAgent streams SSE and isolates actors over the in-process embedded Harnest runtime.
func TestAgentProxyEndToEndWithEmbeddedManager(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		// Decode incoming OpenAI Chat Completions requests to verify streaming mode.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk1, _ := json.Marshal(map[string]any{
			"id":      "chat-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "fused-agent",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Hello from embedded Harnest."}, "finish_reason": nil}},
		})
		chunk2, _ := json.Marshal(map[string]any{
			"id":      "chat-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "fused-agent",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
	}))
	defer gateway.Close()

	identityKey := "test-identity-key-with-at-least-32-characters"
	manager, err := agentbundle.New(agentbundle.Options{
		EngineURL:       "http://127.0.0.1",
		GatewayURL:      gateway.URL + "/v1",
		GatewayKey:      "license-key",
		Model:           "fused-agent",
		IdentityKey:     identityKey,
		RegistryGateway: "true",
	})
	if err != nil {
		t.Fatal(err)
	}
	manager.Start(context.Background())
	defer manager.Close()

	// Wait briefly for in-process initialization to become ready.
	deadline := time.Now().Add(10 * time.Second)
	for manager.Status().State != "ready" {
		if manager.Status().State == "unavailable" || time.Now().After(deadline) {
			t.Fatalf("embedded manager did not become ready: %+v", manager.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
	endpoint, transport := manager.Endpoint()
	actor := accesscontrol.Actor{AccountID: uuid.New(), WorkspaceID: uuid.New(), SubjectID: uuid.New(), Kind: accesscontrol.SubjectUser}

	createReq := httptest.NewRequest(http.MethodPost, "/agent/sessions", strings.NewReader(`{"state":{"title":"Proxy test"}}`))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Cookie", "session=browser-secret")
	createReq = createReq.WithContext(accesscontrol.ContextWithActor(createReq.Context(), actor))
	createRec := httptest.NewRecorder()
	serveFusedAgent(createRec, createReq, endpoint, transport, identityKey)
	// Session creation must succeed through the Engine proxy using the minted HS256 actor token.
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /agent/sessions = %d: %s", createRec.Code, createRec.Body.String())
	}
	var session struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &session); err != nil || session.ID == "" {
		t.Fatalf("invalid session payload: %s", createRec.Body.String())
	}

	turnBody, _ := json.Marshal(map[string]any{"input": "Hi", "sessionId": session.ID, "stream": true})
	turnReq := httptest.NewRequest(http.MethodPost, "/agent/responses", strings.NewReader(string(turnBody)))
	turnReq.Header.Set("Content-Type", "application/json")
	turnReq.Header.Set("Accept", "text/event-stream")
	turnReq = turnReq.WithContext(accesscontrol.ContextWithActor(turnReq.Context(), actor))
	turnRec := httptest.NewRecorder()
	serveFusedAgent(turnRec, turnReq, endpoint, transport, identityKey)
	// Streaming SSE response must complete over the in-memory round-tripper without TCP sockets.
	if turnRec.Code != http.StatusOK || !strings.Contains(turnRec.Body.String(), "Hello from embedded Harnest.") || !strings.Contains(turnRec.Body.String(), "response.completed") {
		t.Fatalf("POST /agent/responses = %d: %s", turnRec.Code, turnRec.Body.String())
	}
}
