package middleware

import (
	"context"
	"net/http"
	"strings"

	"github.com/Usefused/engine/internal/engine/entitlement"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// LicenseEnforcement blocks all Engine HTTP requests when the account has been
// suspended by the Registry. It reads an atomic boolean set by the heartbeat
// goroutine so the check is lock-free and imposes negligible latency.
func LicenseEnforcement(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Billing recovery still passes through authentication and authorization below this runtime gate.
		if licenseRecoveryHTTPPath(r.URL.Path) || billingRecoveryRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		if entitlement.EngineSuspended.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"license suspended"}`))
			return
		}
		if entitlement.EngineHeartbeatLeaseExpired.Load() && licenseRuntimeHTTPRequest(r) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"license verification expired"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func licenseRecoveryHTTPPath(path string) bool {
	return path == "/health" || path == "/auth" || strings.HasPrefix(path, "/auth/")
}

// licenseRuntimeHTTPRequest identifies data-plane HTTP calls whose execution
// must stop when the Registry heartbeat lease is no longer valid.
func licenseRuntimeHTTPRequest(request *http.Request) bool {
	path := request.URL.Path
	// Legacy hosted MCP prefix routes and inbound provider webhooks are runtime data-plane traffic.
	if path == "/mcp/message" || path == "/mcp/call" || strings.HasPrefix(path, "/mcp/") || strings.HasPrefix(path, "/webhook/") {
		return true
	}
	// Exact Fused v1 execution-token runtime endpoints share the same heartbeat lease enforcement.
	if isFusedV1RuntimeHTTPRequest(request) {
		return true
	}
	// Restrict legacy app execution matching strictly to POST /v1/apps/{app_id}/executions.
	if request.Method != http.MethodPost || !strings.HasPrefix(path, "/v1/apps/") {
		return false
	}
	// Match the mounted chi route exactly so administrative methods, trailing
	// slashes, and future app subresources retain their own license policy.
	parts := strings.Split(strings.TrimPrefix(path, "/v1/apps/"), "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] == "executions"
}

// isFusedV1RuntimeHTTPRequest matches the exact Fused v1 execution-token data-plane routes
// so control-plane token, bucket, and trigger management remains operable during heartbeat outages.
func isFusedV1RuntimeHTTPRequest(request *http.Request) bool {
	path := request.URL.Path
	// Single-runtime execution, catalog discovery, substitute derivation, and SSE event stream use exact method+path pairs.
	switch path {
	case "/v1/execute":
		return request.Method == http.MethodPost
	case "/v1/catalog":
		return request.Method == http.MethodGet
	case "/v1/tokens/substitute":
		return request.Method == http.MethodPost
	case "/v1/events/stream":
		return request.Method == http.MethodGet
	case "/v1/events/ack", "/v1/events/nack":
		return request.Method == http.MethodPost
	case "/mcp":
		// Streamable HTTP /mcp handles JSON-RPC POST and session-teardown DELETE traffic.
		return request.Method == http.MethodPost || request.Method == http.MethodDelete
	}
	// Match exact execution receipt read and rerun paths while leaving trailing slashes and unknown subpaths ungated.
	if !strings.HasPrefix(path, "/v1/executions/") || strings.HasSuffix(path, "/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/v1/executions/"), "/")
	// GET /v1/executions/{execution_id} reads a runtime execution receipt.
	if len(parts) == 1 && parts[0] != "" {
		return request.Method == http.MethodGet
	}
	// POST /v1/executions/{execution_id}/rerun replays a terminal runtime execution.
	if len(parts) == 2 && parts[0] != "" && parts[1] == "rerun" {
		return request.Method == http.MethodPost
	}
	return false
}

// UnaryLicenseEnforcement and StreamLicenseEnforcement apply the same runtime
// gate to SDK gRPC operations. Heartbeat recovery is outbound HTTP and is not
// affected by these interceptors.
func UnaryLicenseEnforcement(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if err := grpcLicenseError(); err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func StreamLicenseEnforcement(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if err := grpcLicenseError(); err != nil {
		return err
	}
	return handler(srv, licenseEnforcedServerStream{ServerStream: stream})
}

type licenseEnforcedServerStream struct {
	grpc.ServerStream
}

func (s licenseEnforcedServerStream) SendMsg(message any) error {
	if err := grpcLicenseError(); err != nil {
		return err
	}
	return s.ServerStream.SendMsg(message)
}

func (s licenseEnforcedServerStream) RecvMsg(message any) error {
	if err := grpcLicenseError(); err != nil {
		return err
	}
	return s.ServerStream.RecvMsg(message)
}

func grpcLicenseError() error {
	if entitlement.EngineSuspended.Load() {
		return status.Error(codes.PermissionDenied, "license suspended")
	}
	if entitlement.EngineHeartbeatLeaseExpired.Load() {
		return status.Error(codes.Unavailable, "license verification expired")
	}
	return nil
}

// billingRecoveryRequest opens only the exact control actions needed to repair or cancel an unpaid subscription.
func billingRecoveryRequest(r *http.Request) bool {
	switch r.Method + " " + r.URL.Path { // Prefix matches would inadvertently exempt future runtime actions.
	case "GET /account/billing", "GET /account/billing/access", "POST /account/billing/link", "POST /account/billing/sync":
		return true
	default:
		return false
	}
}
