package fusedagent

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// mintTestToken creates a signed HS256 JWT with caller-controlled header and claim fields for verification tests.
func mintTestToken(t *testing.T, header, claims map[string]any, key string) string {
	t.Helper()
	rawHeader, err := json.Marshal(header)
	// Marshal failures indicate a test fixture bug rather than a token error.
	if err != nil {
		t.Fatal(err)
	}
	rawClaims, err := json.Marshal(claims)
	// Marshal failures indicate a test fixture bug rather than a token error.
	if err != nil {
		t.Fatal(err)
	}
	unsigned := base64.RawURLEncoding.EncodeToString(rawHeader) + "." + base64.RawURLEncoding.EncodeToString(rawClaims)
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(unsigned))
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// TestVerifyFusedBearerEnforcesBoundary checks signature, claims, expiry, scheme, and header size invariants.
func TestVerifyFusedBearerEnforcesBoundary(t *testing.T) {
	now := time.Unix(1700000000, 0)
	key := "test-identity-key-with-at-least-32-characters"
	validClaims := map[string]any{
		"sub":          "acc:ws:user:1",
		"workspace_id": "ws",
		"iss":          "fused-engine",
		"aud":          "fused-agent",
		"iat":          now.Unix() - 10,
		"exp":          now.Unix() + 120,
	}
	validHeader := map[string]any{"alg": "HS256", "typ": "JWT"}

	token := mintTestToken(t, validHeader, validClaims, key)
	got, err := VerifyFusedBearer("Bearer "+token, key, now)
	// A valid Engine-signed token must yield both actor subject and workspace claim.
	if err != nil || got.UserID != "acc:ws:user:1" || got.Claims["workspace_id"] != "ws" {
		t.Fatalf("valid token rejected: %+v %v", got, err)
	}

	cases := []struct {
		name   string
		header string
		key    string
	}{
		{"empty header", "", key},
		{"non-bearer scheme", "Basic " + token, key},
		{"oversized header", "Bearer " + strings.Repeat("a", maxAuthorizationHeaderLength), key},
		{"wrong key", "Bearer " + token, "different-key"},
		{"none algorithm", "Bearer " + mintTestToken(t, map[string]any{"alg": "none"}, validClaims, key), key},
		{"expired token", "Bearer " + mintTestToken(t, validHeader, map[string]any{"sub": "u", "workspace_id": "ws", "iss": "fused-engine", "aud": "fused-agent", "iat": now.Unix() - 120, "exp": now.Unix() - 1}, key), key},
		{"wrong audience", "Bearer " + mintTestToken(t, validHeader, map[string]any{"sub": "u", "workspace_id": "ws", "iss": "fused-engine", "aud": "other", "iat": now.Unix() - 10, "exp": now.Unix() + 60}, key), key},
		{"wrong issuer", "Bearer " + mintTestToken(t, validHeader, map[string]any{"sub": "u", "workspace_id": "ws", "iss": "other", "aud": "fused-agent", "iat": now.Unix() - 10, "exp": now.Unix() + 60}, key), key},
		{"missing workspace", "Bearer " + mintTestToken(t, validHeader, map[string]any{"sub": "u", "iss": "fused-engine", "aud": "fused-agent", "iat": now.Unix() - 10, "exp": now.Unix() + 60}, key), key},
	}
	for _, tc := range cases {
		// Every invalid token form must fail closed so anonymous or cross-tenant calls never proceed.
		t.Run(tc.name, func(t *testing.T) {
			if _, err := VerifyFusedBearer(tc.header, tc.key, now); err == nil {
				t.Fatalf("expected %s to fail verification", tc.name)
			}
		})
	}
}

// TestEmbeddedSkillsCatalogLoadsAllPlaybooks confirms all 8 workspace skills parse and load cleanly.
func TestEmbeddedSkillsCatalogLoadsAllPlaybooks(t *testing.T) {
	src, err := newEmbeddedSkillSource()
	// All bundled skill frontmatter must be valid at startup.
	if err != nil {
		t.Fatal(err)
	}
	page, err := src.ListSkills(context.Background(), "", "", 0)
	// All 8 product skill folders must be exposed in deterministic sorted order.
	if err != nil || len(page.Items) != 8 {
		t.Fatalf("skills = %d, err = %v", len(page.Items), err)
	}
	doc, err := src.LoadSkill(context.Background(), "workspace-drafts", "")
	// Loading a listed skill must return its Markdown playbook body.
	if err != nil || !strings.Contains(doc.Content, "Workspace drafts") {
		t.Fatalf("load workspace-drafts: %+v %v", doc, err)
	}
	// Unknown skill lookups must return an error rather than an empty playbook.
	if _, err := src.LoadSkill(context.Background(), "does-not-exist", ""); err == nil {
		t.Fatal("unknown skill succeeded")
	}
}

// TestClientToolsDeclareAllBrowserSchemas checks that all 13 tools are client-side and update_form_field accepts string or bool.
func TestClientToolsDeclareAllBrowserSchemas(t *testing.T) {
	tools := ClientTools()
	// Every Fused workspace tool must stay present after migration.
	if len(tools) != 13 {
		t.Fatalf("tool count = %d, want 13", len(tools))
	}
	foundUpdate := false
	for _, tool := range tools {
		// No server-side execution tools may be introduced into the workspace assistant.
		if !tool.IsClientTool() {
			t.Fatalf("tool %q is not a client tool", tool.Name())
		}
		// Confirm update_form_field retains its string|boolean union schema.
		if tool.Name() == "update_form_field" {
			foundUpdate = true
			props, _ := tool.InputSchema()["properties"].(map[string]any)
			val, _ := props["value"].(map[string]any)
			anyOf, _ := val["anyOf"].([]map[string]any)
			if len(anyOf) != 2 {
				t.Fatalf("update_form_field value schema missing string|boolean anyOf: %#v", val)
			}
		}
	}
	// Missing update_form_field indicates an incomplete tool registry.
	if !foundUpdate {
		t.Fatal("missing update_form_field tool")
	}
}

// TestGatewayHTTPClientIsolatesHeadersAndBlocksRedirects verifies Registry X-API-Key separation and no-redirect policy.
func TestGatewayHTTPClientIsolatesHeadersAndBlocksRedirects(t *testing.T) {
	var gotAuth, gotAPIKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Exercise redirect refusal on /redirect before checking ordinary header injection.
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/other", http.StatusFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("X-API-Key")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	registryClient := newGatewayHTTPClient("license-key", true)
	resp, err := registryClient.Get(server.URL + "/v1/chat/completions")
	// Registry mode must send both Bearer and X-API-Key credentials.
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotAuth != "Bearer license-key" || gotAPIKey != "license-key" {
		t.Fatalf("registry headers auth=%q apiKey=%q", gotAuth, gotAPIKey)
	}

	customClient := newGatewayHTTPClient("custom-key", false)
	req, _ := http.NewRequest(http.MethodGet, server.URL+"/v1/chat/completions", nil)
	req.Header.Set("X-API-Key", "stale-license")
	resp, err = customClient.Do(req)
	// Custom gateways must send only Bearer auth and never receive X-API-Key.
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotAuth != "Bearer custom-key" || gotAPIKey != "" {
		t.Fatalf("custom headers auth=%q apiKey=%q", gotAuth, gotAPIKey)
	}

	redirectResp, err := registryClient.Get(server.URL + "/redirect")
	// Redirects must stop at the 3xx response rather than forwarding credentials to a new destination.
	if err != nil {
		t.Fatal(err)
	}
	redirectResp.Body.Close()
	if redirectResp.StatusCode != http.StatusFound {
		t.Fatalf("redirect status = %d, want 302", redirectResp.StatusCode)
	}
}
