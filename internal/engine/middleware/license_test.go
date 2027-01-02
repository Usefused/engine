package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/entitlement"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLicenseEnforcement_AllowsRequestsWhenNotSuspended(t *testing.T) {
	entitlement.EngineSuspended.Store(false)
	defer entitlement.EngineSuspended.Store(false)

	handler := LicenseEnforcement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when not suspended, got %d", rec.Code)
	}
	if rec.Body.String() != "ok" {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestLicenseEnforcement_BlocksRequestsWhenSuspended(t *testing.T) {
	entitlement.EngineSuspended.Store(true)
	defer entitlement.EngineSuspended.Store(false)

	handler := LicenseEnforcement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when suspended, got %d", rec.Code)
	}
	if rec.Body.String() != `{"error":"license suspended"}` {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("expected Content-Type application/json, got %s", ct)
	}
}

func TestLicenseEnforcement_BlocksRequestsAfterHeartbeatGraceExpires(t *testing.T) {
	entitlement.LiveEntitlement.Reset()
	t.Cleanup(entitlement.LiveEntitlement.Reset)
	entitlement.MarkHeartbeatSuccess(time.Now().Add(-2 * time.Minute))
	entitlement.EvaluateHeartbeatLease(time.Now(), time.Minute)
	handler := LicenseEnforcement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp/call", nil))

	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"error":"license verification expired"}` {
		t.Fatalf("unexpected expired-license response: %d %s", rec.Code, rec.Body.String())
	}
}

// TestLicenseEnforcement_BlocksRESTExecutionAfterHeartbeatGraceExpires proves
// the direct app data plane observes the same runtime lease as SDK and MCP.
func TestLicenseEnforcement_BlocksRESTExecutionAfterHeartbeatGraceExpires(t *testing.T) {
	entitlement.LiveEntitlement.Reset()
	t.Cleanup(entitlement.LiveEntitlement.Reset)
	entitlement.EngineHeartbeatLeaseExpired.Store(true)
	called := false
	handler := LicenseEnforcement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/apps/app-id/executions", nil))
	if rec.Code != http.StatusServiceUnavailable || called {
		t.Fatalf("expired REST execution status=%d called=%t", rec.Code, called)
	}
}

// TestLicenseEnforcement_RESTExecutionMatcherIsExact proves route-like app
// control requests do not accidentally inherit the runtime heartbeat gate.
func TestLicenseEnforcement_RESTExecutionMatcherIsExact(t *testing.T) {
	entitlement.LiveEntitlement.Reset()
	t.Cleanup(entitlement.LiveEntitlement.Reset)
	entitlement.EngineHeartbeatLeaseExpired.Store(true)
	handler := LicenseEnforcement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	requests := []struct {
		method string
		path   string
	}{
		{method: http.MethodGet, path: "/v1/apps/app-id/executions"},
		{method: http.MethodPost, path: "/v1/apps/app-id/executions/"},
		{method: http.MethodPost, path: "/v1/apps/app-id/executions/retry"},
		{method: http.MethodPost, path: "/v1/apps//executions"},
	}
	for _, request := range requests {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(request.method, request.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status=%d, want unchanged administrative handling", request.method, request.path, rec.Code)
		}
	}
}

func TestLicenseEnforcement_AllowsHealthAndAuthenticationDuringRestriction(t *testing.T) {
	entitlement.LiveEntitlement.Reset()
	t.Cleanup(entitlement.LiveEntitlement.Reset)
	entitlement.EngineSuspended.Store(true)
	handler := LicenseEnforcement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, path := range []string{"/health", "/auth/session", "/auth/license/exchange"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("recovery path %s returned %d", path, rec.Code)
		}
	}
}

func TestLicenseEnforcement_AllowsAdministrativeRoutesDuringHeartbeatOutage(t *testing.T) {
	entitlement.LiveEntitlement.Reset()
	t.Cleanup(entitlement.LiveEntitlement.Reset)
	entitlement.EngineHeartbeatLeaseExpired.Store(true)
	handler := LicenseEnforcement(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/workspace/buckets/old", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("administrative route returned %d during heartbeat outage", rec.Code)
	}
}

func TestLicenseEnforcement_HeartbeatRecoveryClearsExpiredGate(t *testing.T) {
	entitlement.LiveEntitlement.Reset()
	t.Cleanup(entitlement.LiveEntitlement.Reset)
	entitlement.MarkHeartbeatSuccess(time.Now().Add(-2 * time.Minute))
	entitlement.EvaluateHeartbeatLease(time.Now(), time.Minute)
	entitlement.MarkHeartbeatSuccess(time.Now())

	called := false
	_, err := UnaryLicenseEnforcement(context.Background(), nil, nil, func(context.Context, any) (any, error) {
		called = true
		return nil, nil
	})
	if err != nil || !called {
		t.Fatalf("successful heartbeat did not restore gRPC operations: called=%v err=%v", called, err)
	}
}

func TestUnaryLicenseEnforcement_BlocksExpiredLease(t *testing.T) {
	entitlement.LiveEntitlement.Reset()
	t.Cleanup(entitlement.LiveEntitlement.Reset)
	entitlement.EngineHeartbeatLeaseExpired.Store(true)

	_, err := UnaryLicenseEnforcement(context.Background(), nil, nil, func(context.Context, any) (any, error) {
		t.Fatal("handler called while lease expired")
		return nil, nil
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("gRPC status = %v, want %v", status.Code(err), codes.Unavailable)
	}
}

// TestBillingRecoveryKeepsRuntimeBlocked verifies suspension allows only the exact billing recovery contract.
func TestBillingRecoveryKeepsRuntimeBlocked(t *testing.T) {
	entitlement.EngineSuspended.Store(true)
	defer entitlement.EngineSuspended.Store(false)
	for _, tc := range []struct {
		method, path string
		allowed      bool
	}{
		{"GET", "/account/billing", true}, {"GET", "/account/billing/access", true},
		{"POST", "/account/billing/link", true}, {"POST", "/account/billing/sync", true},
		{"POST", "/account/billing/engine", false}, {"DELETE", "/account/billing", false},
		{"GET", "/account/billing/secrets", false}, {"POST", "/v1/apps/example/executions", false},
	} {
		// A recovery exemption continues into the normal authentication/authorization chain.
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
		out := httptest.NewRecorder()
		LicenseEnforcement(next).ServeHTTP(out, httptest.NewRequest(tc.method, tc.path, nil))
		expected := http.StatusForbidden
		if tc.allowed {
			expected = http.StatusUnauthorized
		} // Recovery is not an authorization bypass.
		if out.Code != expected {
			t.Fatalf("%s %s: got %d want %d", tc.method, tc.path, out.Code, expected)
		}
	}
}

// TestLicenseEnforcement_FusedV1RuntimeRoutesHeartbeatGate verifies that exact Fused v1 runtime
// routes stop when the heartbeat lease expires while adjacent control routes stay accessible.
func TestLicenseEnforcement_FusedV1RuntimeRoutesHeartbeatGate(t *testing.T) {
	entitlement.LiveEntitlement.Reset()
	t.Cleanup(entitlement.LiveEntitlement.Reset)
	entitlement.EngineHeartbeatLeaseExpired.Store(true)

	blocked := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/execute"},
		{http.MethodGet, "/v1/catalog"},
		{http.MethodGet, "/v1/executions/exec-123"},
		{http.MethodPost, "/v1/executions/exec-123/rerun"},
		{http.MethodPost, "/v1/tokens/substitute"},
		{http.MethodPost, "/mcp"},
		{http.MethodDelete, "/mcp"},
		{http.MethodGet, "/v1/events/stream"},
	}
	for _, tc := range blocked {
		called := false
		handler := LicenseEnforcement(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		// Every Fused v1 runtime endpoint must return 503 without executing downstream handlers when the lease expires.
		if rec.Code != http.StatusServiceUnavailable || called {
			t.Fatalf("%s %s: got status=%d called=%t, want 503/false", tc.method, tc.path, rec.Code, called)
		}
	}

	allowed := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/tokens"},
		{http.MethodPost, "/v1/tokens"},
		{http.MethodDelete, "/v1/tokens/tok-123"},
		{http.MethodGet, "/v1/token-policies"},
		{http.MethodGet, "/v1/buckets/bucket-123/webhooks"},
		{http.MethodPost, "/v1/buckets/bucket-123/webhooks"},
		{http.MethodGet, "/v1/triggers"},
		{http.MethodPost, "/v1/triggers"},
		{http.MethodGet, "/v1/execute"},
		{http.MethodPost, "/v1/catalog"},
		{http.MethodGet, "/v1/tokens/substitute"},
		{http.MethodPost, "/v1/events/stream"},
		{http.MethodGet, "/mcp"},
		{http.MethodGet, "/v1/executions/exec-123/"},
		{http.MethodPost, "/v1/executions//rerun"},
		{http.MethodDelete, "/v1/executions/exec-123"},
	}
	for _, tc := range allowed {
		called := false
		handler := LicenseEnforcement(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		// Control-plane management and non-runtime methods must not be blocked by heartbeat lease expiry.
		if rec.Code != http.StatusOK || !called {
			t.Fatalf("%s %s: got status=%d called=%t, want 200/true", tc.method, tc.path, rec.Code, called)
		}
	}
}
