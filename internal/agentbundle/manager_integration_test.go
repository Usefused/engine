package agentbundle

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestEmbeddedRuntimeClientToolContinuation verifies progressive skills, SSE client-tool suspension, chained continuation, follow-up memory, and cross-actor isolation.
func TestEmbeddedRuntimeClientToolContinuation(t *testing.T) {
	var calls atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Registry gateway mode must attach both Bearer and X-API-Key model credentials.
		if r.Header.Get("Authorization") != "Bearer model-fixture" || r.Header.Get("X-API-Key") != "model-fixture" {
			t.Errorf("wrong model credentials: auth=%q apiKey=%q", r.Header.Get("Authorization"), r.Header.Get("X-API-Key"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var input map[string]any
		// Broken request serialization should fail this fixture rather than inventing a response.
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Browser tool calls must remain serialized across frontend suspension boundaries.
		if input["parallel_tool_calls"] != false {
			t.Errorf("expected parallel_tool_calls=false, got %#v", input["parallel_tool_calls"])
		}
		number := calls.Add(1)
		message := map[string]any{"role": "assistant", "content": "Updated the app name to Checkout."}
		finish := "stop"
		// Drive skill loading, chained browser client tools, completion, and follow-up session retention.
		switch number {
		// Step 1 confirms the embedded skill index is advertised in the system prompt and loads workspace-drafts.
		case 1:
			encoded, _ := json.Marshal(input["messages"])
			if !bytes.Contains(encoded, []byte("workspace-drafts")) {
				t.Errorf("system prompt missing embedded skill index: %s", encoded)
			}
			message = agentToolFixture("load", "load_skill", `{"skill_name":"workspace-drafts"}`)
			finish = "tool_calls"
		// Step 2 confirms full skill instructions reached the model before reading browser page context.
		case 2:
			encoded, _ := json.Marshal(input["messages"])
			if !bytes.Contains(encoded, []byte("Workspace drafts")) {
				t.Error("skill instructions did not reach model")
			}
			message = agentToolFixture("page", "get_page_context", `{}`)
			finish = "tool_calls"
		// Step 3 chains an edit client tool using the revision returned by the browser.
		case 3:
			message = agentToolFixture("edit", "update_form_field", `{"expected_revision":1,"field_id":"field-1","value":"Checkout"}`)
			finish = "tool_calls"
		// Step 5 verifies the follow-up turn preserves prior session transcript history.
		case 5:
			encoded, _ := json.Marshal(input["messages"])
			if !bytes.Contains(encoded, []byte("Checkout")) {
				t.Error("follow-up lost session history")
			}
			message["content"] = "The name remains Checkout."
		}
		agentModelFixture(w, input["stream"] == true, message, finish)
	}))
	defer gateway.Close()

	manager, err := New(Options{
		EngineURL:       "http://127.0.0.1",
		GatewayURL:      gateway.URL + "/v1",
		GatewayKey:      "model-fixture",
		Model:           "fused-fixture",
		IdentityKey:     "test-identity-key-with-at-least-32-characters",
		RegistryGateway: "true",
	})
	// Configuration errors must fail before starting the runtime.
	if err != nil {
		t.Fatal(err)
	}
	manager.Start(context.Background())
	defer manager.Close()
	waitAgentFixture(t, manager)

	endpoint, transport := manager.Endpoint()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	bearer := "Bearer " + agentTestIdentity("actor-one")
	session := agentRequestFixture(t, client, endpoint+"/sessions", bearer, map[string]any{"state": map[string]string{"title": "Fixture"}})
	first := agentRequestFixture(t, client, endpoint+"/responses", bearer, map[string]any{"input": "Rename the app to Checkout.", "sessionId": session["id"], "stream": true})
	action, _ := first["requiredAction"].(map[string]any)
	// The first frontend action must be a read before any update can be grounded.
	if action["name"] != "get_page_context" {
		t.Fatalf("missing read action: %#v", first)
	}
	second := agentRequestFixture(t, client, endpoint+"/client-tools/"+fmt.Sprint(action["id"]), bearer, map[string]any{
		"output": map[string]any{
			"revision": 1,
			"fields":   []any{map[string]any{"id": "field-1", "label": "Name", "value": "Old", "editable": true}},
		},
	})
	action, _ = second["requiredAction"].(map[string]any)
	// Chained frontend tools must remain in the same suspended response.
	if action["name"] != "update_form_field" {
		t.Fatalf("missing edit action: %#v", second)
	}
	result := agentRequestFixture(t, client, endpoint+"/client-tools/"+fmt.Sprint(action["id"]), bearer, map[string]any{
		"output": map[string]any{"updated": true, "value": "Checkout"},
	})
	// A tool result must reach the model before final completion.
	if result["status"] != "completed" {
		t.Fatalf("continuation failed: %#v", result)
	}
	followup := agentRequestFixture(t, client, endpoint+"/responses", bearer, map[string]any{"input": "What is the name now?", "sessionId": session["id"], "stream": true})
	// Follow-up turn must complete cleanly on the fifth model call with retained history.
	if followup["status"] != "completed" || calls.Load() != 5 {
		t.Fatalf("follow-up failed: %#v calls=%d", followup, calls.Load())
	}

	// Verify session transcript endpoint returns messages compatible with the UI history restore.
	msgReq, _ := http.NewRequest(http.MethodGet, endpoint+"/sessions/"+fmt.Sprint(session["id"])+"/messages?limit=100", nil)
	msgReq.Header.Set("Authorization", bearer)
	msgResp, err := client.Do(msgReq)
	if err != nil || msgResp.StatusCode != http.StatusOK {
		t.Fatalf("messages request failed: %v %v", msgResp, err)
	}
	defer msgResp.Body.Close()
	var page struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.NewDecoder(msgResp.Body).Decode(&page); err != nil || len(page.Messages) < 2 {
		t.Fatalf("unexpected messages payload: %+v %v", page, err)
	}

	// Knowing a session ID must never grant another actor access to its state or messages.
	crossReq, _ := http.NewRequest(http.MethodGet, endpoint+"/sessions/"+fmt.Sprint(session["id"]), nil)
	crossReq.Header.Set("Authorization", "Bearer "+agentTestIdentity("actor-two"))
	crossResp, err := client.Do(crossReq)
	if err != nil {
		t.Fatal(err)
	}
	defer crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusForbidden && crossResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-actor session access: %d", crossResp.StatusCode)
	}
}

// TestCustomGatewayOmitsRegistryLicenseHeader verifies custom OpenAI-compatible gateways never receive X-API-Key.
func TestCustomGatewayOmitsRegistryLicenseHeader(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Custom providers must receive Bearer auth only, never the Registry X-API-Key header.
		if r.Header.Get("Authorization") != "Bearer custom-secret" || r.Header.Get("X-API-Key") != "" {
			t.Errorf("unexpected custom gateway headers: auth=%q apiKey=%q", r.Header.Get("Authorization"), r.Header.Get("X-API-Key"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var input map[string]any
		_ = json.NewDecoder(r.Body).Decode(&input)
		agentModelFixture(w, input["stream"] == true, map[string]any{"role": "assistant", "content": "Custom reply."}, "stop")
	}))
	defer gateway.Close()

	manager, err := New(Options{
		EngineURL:       "http://127.0.0.1",
		GatewayURL:      gateway.URL + "/v1",
		GatewayKey:      "custom-secret",
		Model:           "deepseek/deepseek-flash",
		IdentityKey:     "test-identity-key-with-at-least-32-characters",
		RegistryGateway: "false",
	})
	if err != nil {
		t.Fatal(err)
	}
	manager.Start(context.Background())
	defer manager.Close()
	waitAgentFixture(t, manager)

	endpoint, transport := manager.Endpoint()
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second}
	bearer := "Bearer " + agentTestIdentity("actor-one")
	res := agentRequestFixture(t, client, endpoint+"/responses", bearer, map[string]any{"input": "Hello", "stream": true})
	// Custom gateway reply must reach the caller with completed status.
	if res["status"] != "completed" || res["outputText"] != "Custom reply." {
		t.Fatalf("custom gateway response failed: %#v", res)
	}
}

// agentToolFixture builds a provider response in the same tool-call shape used by Registry streaming.
func agentToolFixture(id, name, args string) map[string]any {
	return map[string]any{
		"role":    "assistant",
		"content": nil,
		"tool_calls": []any{map[string]any{
			"index": 0,
			"id":    id,
			"type":  "function",
			"function": map[string]any{
				"name":      name,
				"arguments": args,
			},
		}},
	}
}

// agentModelFixture emits OpenAI-compatible SSE chunks or JSON completions matching the requested stream mode.
func agentModelFixture(w http.ResponseWriter, stream bool, message map[string]any, finish string) {
	response := map[string]any{
		"id":      "chat-fixture",
		"object":  "chat.completion",
		"created": 1234567,
		"model":   "fused-fixture",
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
	}
	// Streaming uses complete bounded chunks so the fixture is deterministic across runtimes.
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		response["object"] = "chat.completion.chunk"
		response["choices"] = []any{map[string]any{"index": 0, "delta": message, "finish_reason": nil}}
		data, _ := json.Marshal(response)
		fmt.Fprintf(w, "data: %s\n\n", data)
		response["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}
		data, _ = json.Marshal(response)
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// waitAgentFixture polls manager startup with a bounded deadline so initialization failures fail immediately.
func waitAgentFixture(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		status := m.Status()
		// Readiness confirms the embedded Harnest runtime finished wiring its handler.
		if status.State == "ready" {
			return
		}
		// Surface startup errors immediately instead of waiting out the deadline.
		if status.State == "unavailable" {
			t.Fatalf("embedded agent unavailable: %s", status.Message)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("agent startup timed out")
}

// agentRequestFixture returns the completed or suspended response from either JSON or SSE responses.
func agentRequestFixture(t *testing.T, client *http.Client, url, bearer string, payload any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(payload)
	request, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	request.Header.Set("Authorization", bearer)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	// Network or in-memory dispatch failures cannot become empty successful fixtures.
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	// Reject protocol errors before decoding.
	if response.StatusCode >= 300 {
		data, _ := io.ReadAll(response.Body)
		t.Fatalf("%s: %d %s", url, response.StatusCode, data)
	}
	var result map[string]any
	// Continuations and session creation return plain JSON payloads.
	if !strings.Contains(response.Header.Get("Content-Type"), "event-stream") {
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		// Ignore SSE event/blank framing lines rather than parsing them as JSON.
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &event); err != nil {
			t.Fatal(err)
		}
		// Preserve only the authoritative terminal completion event.
		if event["type"] == "response.completed" {
			result = event
		}
		// Fail immediately on protocol error frames.
		if event["type"] == "error" {
			t.Fatalf("agent response error: %#v", event)
		}
	}
	// Truncated streams are not successful replies.
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

// agentTestIdentity reproduces the Engine's signed actor boundary without needing workspace credentials.
func agentTestIdentity(subject string) string {
	body, _ := json.Marshal(map[string]any{
		"sub":          subject,
		"workspace_id": "test-workspace",
		"iss":          "fused-engine",
		"aud":          "fused-agent",
		"iat":          time.Now().Unix(),
		"exp":          time.Now().Add(time.Minute).Unix(),
	})
	raw := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(body)
	mac := hmac.New(sha256.New, []byte("test-identity-key-with-at-least-32-characters"))
	_, _ = mac.Write([]byte(raw))
	return raw + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
