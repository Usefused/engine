package agentbundle

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// TestManagerFailureDoesNotExposeEndpoint ensures invalid configuration fails closed without exposing a handler.
func TestManagerFailureDoesNotExposeEndpoint(t *testing.T) {
	manager, err := New(Options{EngineURL: "http://127.0.0.1:1234"})
	// Baseline constructor accepts an Engine URL and defers full runtime validation to Start.
	if err != nil {
		t.Fatal(err)
	}
	manager.Start(context.Background())
	defer manager.Close()
	select {
	// Startup must fail promptly when gateway and identity settings are missing.
	case <-manager.done:
	case <-time.After(3 * time.Second):
		t.Fatal("manager did not report failure")
	}
	// Failed initialization must remain unavailable and never publish a transport.
	if manager.Status().State != "unavailable" {
		t.Fatal(manager.Status())
	}
	if endpoint, transport := manager.Endpoint(); endpoint != "" || transport != nil {
		t.Fatalf("unexpected endpoint=%q transport=%v", endpoint, transport)
	}
	if manager.Handler() != nil {
		t.Fatal("expected nil handler when unavailable")
	}
}

// TestEmbeddedRuntimeLifecycle verifies zero-TCP startup, authentication enforcement, and clean shutdown revocation.
func TestEmbeddedRuntimeLifecycle(t *testing.T) {
	manager, err := New(Options{
		EngineURL:       "http://127.0.0.1:1234",
		GatewayURL:      "https://registry.invalid/agent/v1",
		GatewayKey:      "test-license",
		IdentityKey:     "test-identity-key-with-at-least-32-characters",
		Model:           "fused-agent",
		RegistryGateway: "true",
	})
	// Valid configuration must construct cleanly before starting the runtime.
	if err != nil {
		t.Fatal(err)
	}
	manager.Start(context.Background())
	defer manager.Close()
	waitAgentFixture(t, manager)

	endpoint, transport := manager.Endpoint()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}

	healthResp, err := client.Get(endpoint + "/healthz")
	// Health endpoint must succeed over the in-memory round-tripper without authentication.
	if err != nil || healthResp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz failed: resp=%v err=%v", healthResp, err)
	}
	healthResp.Body.Close()

	unauthResp, err := client.Get(endpoint + "/agent")
	// Unauthenticated callers must be rejected by the embedded OnAuthenticate hook.
	if err != nil || unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /agent = %v err=%v, want 401", unauthResp, err)
	}
	unauthResp.Body.Close()

	authedReq, _ := http.NewRequest(http.MethodGet, endpoint+"/agent", nil)
	authedReq.Header.Set("Authorization", "Bearer "+agentTestIdentity("actor-one"))
	authedResp, err := client.Do(authedReq)
	// Verified Engine-signed identities must be admitted to /agent.
	if err != nil || authedResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /agent = %v err=%v, want 200", authedResp, err)
	}
	authedResp.Body.Close()

	// Closing the manager must transition state out of ready and revoke its transport.
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if manager.Status().State == "ready" {
		t.Fatal("agent still ready after shutdown")
	}
	if ep, rt := manager.Endpoint(); ep != "" || rt != nil {
		t.Fatalf("endpoint survived shutdown: %q %v", ep, rt)
	}
}
