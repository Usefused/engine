package fused

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var uuidV4Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type recordedRequest struct {
	method   string
	path     string
	rawPath  string
	headers  http.Header
	bodyText string
}

// intPtr allocates a pointer to an int literal for optional request fields in tests.
func intPtr(v int) *int {
	return &v
}

// writeJSON writes a JSON HTTP response from a test handler.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// startMockEngine boots an httptest loopback server recording every request and constructing a Client.
func startMockEngine(
	t *testing.T,
	handler func(w http.ResponseWriter, r *http.Request, rec recordedRequest),
	mutateCfg func(*Config),
) (*Client, *[]recordedRequest, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var recorded []recordedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		rec := recordedRequest{
			method:   r.Method,
			path:     r.URL.Path,
			rawPath:  r.URL.EscapedPath(),
			headers:  r.Header.Clone(),
			bodyText: string(bodyBytes),
		}
		mu.Lock()
		recorded = append(recorded, rec)
		mu.Unlock()
		handler(w, r, rec)
	}))
	t.Cleanup(srv.Close)

	cfg := Config{
		EngineURL:        srv.URL,
		Token:            "fused-root-test-token-secret",
		Timeout:          2 * time.Second,
		MaxResponseBytes: 4096,
	}
	// Allow individual tests to customize client timeouts, byte ceilings, or transports.
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}
	client, err := New(cfg)
	// Fail immediately if test fixture client construction returns an unexpected error.
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	return client, &recorded, &mu
}

// assertRuntimeError asserts err is a *RuntimeError with expected code, status, retryable, and executionID.
func assertRuntimeError(t *testing.T, err error, code string, status int, retryable bool, executionID string) *RuntimeError {
	t.Helper()
	// Fail immediately if the expected failure unexpectedly succeeded.
	if err == nil {
		t.Fatalf("expected RuntimeError %q, got nil", code)
	}
	var rtErr *RuntimeError
	// Confirm the error exposes typed *RuntimeError metadata.
	if !errors.As(err, &rtErr) {
		t.Fatalf("expected *RuntimeError, got %T (%v)", err, err)
	}
	// Verify every sanitized field and confirm Error() equals strictly Code.
	if rtErr.Code != code || rtErr.Error() != code {
		t.Fatalf("code mismatch: got code=%q Error()=%q, want %q", rtErr.Code, rtErr.Error(), code)
	}
	if rtErr.Status != status {
		t.Fatalf("status mismatch for %s: got %d, want %d", code, rtErr.Status, status)
	}
	if rtErr.Retryable != retryable {
		t.Fatalf("retryable mismatch for %s: got %v, want %v", code, rtErr.Retryable, retryable)
	}
	if rtErr.ExecutionID != executionID {
		t.Fatalf("executionID mismatch for %s: got %q, want %q", code, rtErr.ExecutionID, executionID)
	}
	return rtErr
}

// TestValidateEngineOrigin verifies HTTPS enforcement, loopback IP allowances, and URL pollution rejection.
func TestValidateEngineOrigin(t *testing.T) {
	validCases := [][2]string{
		{"https://engine.example", "https://engine.example"},
		{"https://engine.example/", "https://engine.example"},
		{"https://engine.example:443/", "https://engine.example"},
		{"https://engine.example:8443/", "https://engine.example:8443"},
		{"HTTPS://ENGINE.EXAMPLE:8443/", "https://engine.example:8443"},
		{"http://127.0.0.1:28081", "http://127.0.0.1:28081"},
		{"http://127.0.0.1:80/", "http://127.0.0.1"},
		{"http://127.10.20.30:28081/", "http://127.10.20.30:28081"},
		{"http://[::1]:28081", "http://[::1]:28081"},
		{"http://[0:0:0:0:0:0:0:1]:28081/", "http://[::1]:28081"},
		{"https://127.0.0.1:8443", "https://127.0.0.1:8443"},
	}
	for _, tc := range validCases {
		got, err := ValidateEngineOrigin(tc[0])
		if err != nil {
			t.Fatalf("ValidateEngineOrigin(%q) unexpected error: %v", tc[0], err)
		}
		if got != tc[1] {
			t.Fatalf("ValidateEngineOrigin(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}

	rejectedCases := []string{
		"",
		"http://engine.example",
		"http://engine.example:28081",
		"http://localhost:28081",
		"http://127.0.0.1.evil.example:28081",
		"http://127.01.0.1:28081",
		"http://127.1:28081",
		"http://0.0.0.0:28081",
		"http://192.168.1.10:28081",
		"http://[::ffff:127.0.0.1]:28081",
		"https://user:pass@engine.example",
		"https://token@engine.example",
		"https://@engine.example",
		"https://:@engine.example",
		"https://engine.example/v1",
		"https://engine.example/foo/..",
		"https://engine.example/./",
		"https://engine.example//",
		"https://engine.example?token=secret",
		"https://engine.example#fragment",
		" https://engine.example",
		"https://engine.example ",
		"https://engine.example\\@evil.example",
		"https://engine.example\r\nX-Injected: 1",
		"https://engine.example:0",
		"https://engine.example:70000",
		"https://engine.example:abc",
		"https://bad<host>.example",
		"https://bad>host.example",
		`https://bad"host.example`,
		"https://bad;host.example",
		"https://bad,host.example",
		"https://bad^host.example",
		"https://bad|host.example",
		"grpc://127.0.0.1:50051",
		"javascript:alert(1)",
	}
	for _, candidate := range rejectedCases {
		if _, err := ValidateEngineOrigin(candidate); err == nil {
			t.Fatalf("expected origin to be rejected: %q", candidate)
		}
	}

	// Confirm plaintext non-loopback HTTP surfaces the HTTPS-required message explicitly.
	if _, err := ValidateEngineOrigin("http://localhost:28081"); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("expected HTTPS error for http://localhost, got %v", err)
	}
}

// TestCallExecuteRawAndCallRaw verifies POST /v1/execute wire JSON, generic decoding, and status handling.
func TestCallExecuteRawAndCallRaw(t *testing.T) {
	type invoiceIn struct {
		InvoiceID string `json:"invoiceId"`
	}
	type invoiceOut struct {
		ID          string `json:"id"`
		AmountCents int    `json:"amountCents"`
	}

	client, recorded, mu := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, rec recordedRequest) {
		// Validate core HTTP contract headers on every execute request.
		if rec.method != http.MethodPost || rec.path != "/v1/execute" {
			t.Errorf("unexpected method/path: %s %s", rec.method, rec.path)
		}
		if rec.headers.Get("Authorization") != "Bearer fused-root-test-token-secret" {
			t.Errorf("unexpected auth header: %q", rec.headers.Get("Authorization"))
		}
		if rec.headers.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected content-type: %q", rec.headers.Get("Content-Type"))
		}

		var body map[string]any
		_ = json.Unmarshal([]byte(rec.bodyText), &body)
		op, _ := body["operation"].(string)

		// Serve distinct execution lifecycle responses per operation.
		switch op {
		case "acme-billing:getInvoice":
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId":     "exec_invoice_1",
				"operation":       op,
				"kind":            "service",
				"status":          "succeeded",
				"output":          map[string]any{"id": "inv_123", "amountCents": 4200},
				"bucket_id":       "bucket_prod",
				"token_id":        "tok_root",
				"parent_token_id": nil,
			})
		case "billing-ops:refundInvoice":
			writeJSON(w, http.StatusAccepted, map[string]any{
				"execution_id": "exec_refund_2",
				"operation":    op,
				"kind":         "app",
				"status":       "pending",
				"read_handle":  "handle_abc123",
				"replayed":     false,
				"attempt":      1,
				"created_at":   "2026-12-28T22:00:00Z",
			})
		case "acme-billing:checkFlag":
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_flag_3",
				"status":      "completed",
				"output":      false,
			})
		case "billing-ops:queuedJob":
			writeJSON(w, http.StatusAccepted, map[string]any{
				"executionId": "exec_queued_4",
				"status":      "queued",
			})
		case "billing-ops:runningJob":
			writeJSON(w, http.StatusAccepted, map[string]any{
				"executionId": "exec_running_5",
				"status":      "running",
			})
		case "billing-ops:uncertainWrite":
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_indeterminate_6",
				"status":      "indeterminate",
				"statusCode":  504,
			})
		case "billing-ops:cancelledJob":
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_cancelled_7",
				"status":      "cancelled",
				"statusCode":  499,
			})
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "operation_not_found"}})
		}
	}, nil)

	// Confirm String() and GoString() never expose the bearer credential via %v, %+v, or %#v.
	for _, formatted := range []string{fmt.Sprint(client), fmt.Sprintf("%+v", client), fmt.Sprintf("%#v", client)} {
		if strings.Contains(formatted, "fused-root-test-token-secret") {
			t.Fatalf("Client formatting leaked bearer token: %s", formatted)
		}
	}
	// Confirm Config String() and GoString() redact Token on both value and pointer receivers.
	sampleCfg := Config{EngineURL: "https://engine.example", Token: "fused-cfg-secret-token"}
	for _, formatted := range []string{
		fmt.Sprintf("%+v", sampleCfg),
		fmt.Sprintf("%#v", sampleCfg),
		fmt.Sprintf("%+v", &sampleCfg),
		fmt.Sprintf("%#v", &sampleCfg),
	} {
		if strings.Contains(formatted, "fused-cfg-secret-token") {
			t.Fatalf("Config formatting leaked bearer token: %s", formatted)
		}
	}

	ctx := context.Background()
	invoice, err := Call[invoiceIn, invoiceOut](
		ctx,
		client,
		"acme-billing:getInvoice",
		invoiceIn{InvoiceID: "inv_123"},
		WithIdempotencyKey("idem-invoice-1"),
		WithSelector(Selector{
			EndUserRef:  "cust_42",
			AuthType:    "oauth2",
			AuthName:    "acme_oauth",
			ResourceID:  "res_9",
			Environment: "prod",
		}),
		WithPagination(Pagination{MaxPages: 3}),
		WithWaitSeconds(10),
	)
	if err != nil {
		t.Fatalf("Call() failed: %v", err)
	}
	if invoice.Status != StatusSucceeded || invoice.Output != (invoiceOut{ID: "inv_123", AmountCents: 4200}) {
		t.Fatalf("unexpected invoice receipt: %+v", invoice)
	}

	mu.Lock()
	firstReq := (*recorded)[0]
	mu.Unlock()
	if firstReq.headers.Get("Idempotency-Key") != "idem-invoice-1" {
		t.Fatalf("unexpected Idempotency-Key: %q", firstReq.headers.Get("Idempotency-Key"))
	}
	if firstReq.headers.Get("Prefer") != "wait=10" {
		t.Fatalf("unexpected Prefer: %q", firstReq.headers.Get("Prefer"))
	}
	var sentBody map[string]any
	if err := json.Unmarshal([]byte(firstReq.bodyText), &sentBody); err != nil {
		t.Fatalf("invalid sent JSON: %v", err)
	}
	selectorMap := sentBody["selector"].(map[string]any)
	if selectorMap["end_user_ref"] != "cust_42" || selectorMap["auth_name"] != "acme_oauth" || selectorMap["resource_id"] != "res_9" {
		t.Fatalf("unexpected selector wire body: %#v", selectorMap)
	}
	paginationMap := sentBody["pagination"].(map[string]any)
	if paginationMap["max_pages"] != float64(3) {
		t.Fatalf("unexpected pagination wire body: %#v", paginationMap)
	}

	// Call returns full pending receipt without raising an error.
	rawPending, err := Call[map[string]any, map[string]any](
		ctx,
		client,
		"billing-ops:refundInvoice",
		map[string]any{"invoiceId": "inv_123", "reason": "duplicate_charge"},
		WithAsync(),
		WithWaitSeconds(0),
	)
	if err != nil {
		t.Fatalf("Call(async) failed: %v", err)
	}
	if rawPending.ExecutionID != "exec_refund_2" || rawPending.Status != StatusPending || rawPending.ReadHandle != "handle_abc123" {
		t.Fatalf("unexpected pending receipt: %+v", rawPending)
	}
	// Confirm ExecutionReceipt redacts ReadHandle across %+v and %#v on both value and pointer receivers.
	for _, formatted := range []string{
		fmt.Sprintf("%+v", rawPending),
		fmt.Sprintf("%#v", rawPending),
		fmt.Sprintf("%+v", &rawPending),
		fmt.Sprintf("%#v", &rawPending),
	} {
		if strings.Contains(formatted, "handle_abc123") {
			t.Fatalf("ExecutionReceipt formatting leaked read_handle: %s", formatted)
		}
	}
	if rawPending.Replayed == nil || *rawPending.Replayed != false || rawPending.Attempt == nil || *rawPending.Attempt != 1 {
		t.Fatalf("unexpected receipt metadata: %+v", rawPending)
	}
	mu.Lock()
	secondPrefer := (*recorded)[1].headers.Get("Prefer")
	mu.Unlock()
	if secondPrefer != "respond-async, wait=0" {
		t.Fatalf("unexpected Prefer header: %q", secondPrefer)
	}

	// CallRaw with nil input normalizes input to `{}` and preserves falsy `false` output on ExecutionReceipt.Output.
	rawFlag, err := client.CallRaw(ctx, "acme-billing:checkFlag", nil)
	if err != nil {
		t.Fatalf("CallRaw(checkFlag) failed: %v", err)
	}
	if rawFlag.Status != StatusCompleted || string(rawFlag.Output) != "false" {
		t.Fatalf("expected completed raw false output, got status=%q output=%q", rawFlag.Status, string(rawFlag.Output))
	}
	mu.Lock()
	flagBody := (*recorded)[2].bodyText
	mu.Unlock()
	if !strings.Contains(flagBody, `"input":{}`) {
		t.Fatalf("expected nil input normalized to {}, got %s", flagBody)
	}

	// Generic Call[any, bool] decodes falsy `false` cleanly on ExecutionReceipt.Output.
	flagRes, err := Call[any, bool](ctx, client, "acme-billing:checkFlag", nil)
	if err != nil || flagRes.Status != StatusCompleted || flagRes.Output != false {
		t.Fatalf("expected completed false receipt, got %+v err=%v", flagRes, err)
	}

	// Queued and running return their non-terminal ExecutionReceipt cleanly.
	queuedRes, err := Call[struct{}, any](ctx, client, "billing-ops:queuedJob", struct{}{})
	if err != nil || queuedRes.Status != StatusQueued || queuedRes.ExecutionID != "exec_queued_4" {
		t.Fatalf("unexpected queued receipt: %+v err=%v", queuedRes, err)
	}
	runningRes, err := Call[struct{}, any](ctx, client, "billing-ops:runningJob", struct{}{})
	if err != nil || runningRes.Status != StatusRunning || runningRes.ExecutionID != "exec_running_5" {
		t.Fatalf("unexpected running receipt: %+v err=%v", runningRes, err)
	}

	// Indeterminate returns StatusIndeterminate with synthesized non-retryable ExecutionErrorDetail.
	indRes, err := Call[struct{}, any](ctx, client, "billing-ops:uncertainWrite", struct{}{})
	if err != nil || indRes.Status != StatusIndeterminate || indRes.Error == nil || indRes.Error.Code != CodeExecutionIndeterminate || indRes.StatusCode == nil || *indRes.StatusCode != 504 {
		t.Fatalf("unexpected indeterminate receipt: %+v err=%v", indRes, err)
	}

	// Cancelled returns StatusCancelled with synthesized non-retryable EXECUTION_CANCELLED error.
	cancelRes, err := Call[struct{}, any](ctx, client, "billing-ops:cancelledJob", struct{}{})
	if err != nil || cancelRes.Status != StatusCancelled || cancelRes.Error == nil || cancelRes.Error.Code != CodeExecutionCancelled || cancelRes.StatusCode == nil || *cancelRes.StatusCode != 499 {
		t.Fatalf("unexpected cancelled receipt: %+v err=%v", cancelRes, err)
	}
}

// TestCatalog verifies GET /v1/catalog normalization and fail-closed validation on malformed payloads.
func TestCatalog(t *testing.T) {
	var invalidMode atomic.Bool
	client, _, _ := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, rec recordedRequest) {
		if rec.method != http.MethodGet || rec.path != "/v1/catalog" {
			t.Errorf("unexpected catalog request: %s %s", rec.method, rec.path)
		}
		if rec.headers.Get("Content-Type") != "" {
			t.Errorf("unexpected Content-Type on GET: %q", rec.headers.Get("Content-Type"))
		}
		// Toggle between valid catalog envelope and malformed operations payload.
		if invalidMode.Load() {
			writeJSON(w, http.StatusOK, map[string]any{"operations": "not-an-array"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"schema_version": "1",
			"transports":     []string{"runtime", "mcp"},
			"operations": []map[string]any{
				{
					"operation":      "acme-billing:getInvoice",
					"kind":           "service",
					"target":         "acme-billing",
					"version":        "1.0.0",
					"description":    "Fetch one invoice",
					"idempotency":    "on",
					"input_schema":   map[string]any{"type": "object"},
					"output_schema":  map[string]any{"type": "object"},
					"input_optional": false,
				},
			},
			"events": []map[string]any{
				{
					"event":          "github/repo-a:push",
					"service":        "github",
					"webhook_name":   "repo-a",
					"description":    "Push event",
					"payload_schema": map[string]any{"type": "object"},
				},
			},
		})
	}, nil)

	cat, err := client.Catalog(context.Background())
	if err != nil {
		t.Fatalf("Catalog() failed: %v", err)
	}
	if cat.SchemaVersion != "1" || len(cat.Operations) != 1 || len(cat.Events) != 1 || len(cat.Transports) != 2 {
		t.Fatalf("unexpected catalog response: %+v", cat)
	}
	if cat.Operations[0].Operation != "acme-billing:getInvoice" || cat.Operations[0].InputOptional == nil || *cat.Operations[0].InputOptional != false {
		t.Fatalf("unexpected catalog operation: %+v", cat.Operations[0])
	}
	if cat.Events[0].WebhookName != "repo-a" {
		t.Fatalf("unexpected catalog event: %+v", cat.Events[0])
	}

	invalidMode.Store(true)
	_, err = client.Catalog(context.Background())
	assertRuntimeError(t, err, CodeResponseInvalid, 200, false, "")
}

// TestExecutionsGetAndRerun verifies encoded routes, read handles, Prefer/idempotency headers, and local guards.
func TestExecutionsGetAndRerun(t *testing.T) {
	client, recorded, mu := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, rec recordedRequest) {
		// Verify percent-encoded execution ID path on GET route.
		if rec.method == http.MethodGet && rec.rawPath == "/v1/executions/exec_01%3Aalpha" {
			if rec.headers.Get("X-Execution-Read-Handle") != "rh_secret_handle" {
				t.Errorf("missing read handle on get: %q", rec.headers.Get("X-Execution-Read-Handle"))
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_01:alpha",
				"status":      "succeeded",
				"output":      map[string]any{"refundId": "ref_77"},
				"completedAt": "2026-12-28T22:10:00Z",
			})
			return
		}
		// Verify percent-encoded execution ID path and headers on POST rerun route.
		if rec.method == http.MethodPost && rec.rawPath == "/v1/executions/exec_01%3Aalpha/rerun" {
			if rec.headers.Get("X-Execution-Read-Handle") != "rh_rerun_handle" {
				t.Errorf("missing read handle on rerun: %q", rec.headers.Get("X-Execution-Read-Handle"))
			}
			if rec.headers.Get("Idempotency-Key") != "rerun-key-1" {
				t.Errorf("unexpected rerun idempotency key: %q", rec.headers.Get("Idempotency-Key"))
			}
			if rec.headers.Get("Prefer") != "respond-async, wait=5" {
				t.Errorf("unexpected rerun prefer: %q", rec.headers.Get("Prefer"))
			}
			if rec.bodyText != "{}" {
				t.Errorf("expected empty JSON object body on rerun, got %q", rec.bodyText)
			}
			writeJSON(w, http.StatusAccepted, map[string]any{
				"executionId": "exec_01:alpha",
				"status":      "running",
				"attempt":     2,
			})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "execution_not_found"}})
	}, nil)

	ctx := context.Background()
	fetched, err := client.Executions().Get(ctx, "exec_01:alpha", WithReadHandle("rh_secret_handle"))
	if err != nil {
		t.Fatalf("Executions().Get failed: %v", err)
	}
	if fetched.ExecutionID != "exec_01:alpha" || fetched.Status != "succeeded" || string(fetched.Output) != `{"refundId":"ref_77"}` {
		t.Fatalf("unexpected fetched receipt: %+v", fetched)
	}

	rerun, err := client.Executions().Rerun(
		ctx,
		"exec_01:alpha",
		WithReadHandle("rh_rerun_handle"),
		WithIdempotencyKey("rerun-key-1"),
		WithAsync(),
		WithWaitSeconds(5),
	)
	if err != nil {
		t.Fatalf("Executions().Rerun failed: %v", err)
	}
	if rerun.Status != "running" || rerun.Attempt == nil || *rerun.Attempt != 2 {
		t.Fatalf("unexpected rerun receipt: %+v", rerun)
	}

	// Reject malformed execution IDs and non-ASCII headers locally without making HTTP calls.
	mu.Lock()
	priorCount := len(*recorded)
	mu.Unlock()
	for _, badID := range []string{"", "..", "../tokens", "a/b", "exec id", "-leading", "exec?x=1", "exec#frag", "execé"} {
		if _, err := client.Executions().Get(ctx, badID); err == nil {
			t.Fatalf("expected local error for executionID %q on Get", badID)
		}
		if _, err := client.Executions().Rerun(ctx, badID); err == nil {
			t.Fatalf("expected local error for executionID %q on Rerun", badID)
		}
	}
	for _, badHandle := range []string{"", "handle-café", "handle space", "handle\r\nX: 1"} {
		if _, err := client.Executions().Get(ctx, "exec_01", WithReadHandle(badHandle)); err == nil {
			t.Fatalf("expected local error for readHandle %q on Get", badHandle)
		}
		if _, err := client.Executions().Rerun(ctx, "exec_01", WithReadHandle(badHandle)); err == nil {
			t.Fatalf("expected local error for readHandle %q on Rerun", badHandle)
		}
	}
	if _, err := client.Executions().Rerun(ctx, "exec_01", WithIdempotencyKey("idem-café")); err == nil {
		t.Fatal("expected local error for non-ASCII rerun idempotency key")
	}
	mu.Lock()
	afterCount := len(*recorded)
	mu.Unlock()
	if afterCount != priorCount {
		t.Fatalf("expected zero HTTP requests for invalid local args, got %d extra", afterCount-priorCount)
	}
}

// TestTokensCreateSubstitute verifies §3.1 wire JSON, 403 handling, depth-1 can_delegate checks, and local guards.
func TestTokensCreateSubstitute(t *testing.T) {
	var modeMu sync.Mutex
	responseMode := "ok"

	client, recorded, mu := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, rec recordedRequest) {
		if rec.method != http.MethodPost || rec.path != "/v1/tokens/substitute" {
			t.Errorf("unexpected substitute route: %s %s", rec.method, rec.path)
		}
		modeMu.Lock()
		mode := responseMode
		modeMu.Unlock()

		// Simulate valid issuance, 403 depth-2 rejection, and anomalous can_delegate payloads.
		switch mode {
		case "forbidden":
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": map[string]any{
					"code":    "token_delegation_forbidden",
					"message": "substitute token secret_hash_xyz cannot delegate further",
				},
			})
		case "true", "string_true", "string_false", "int_one", "int_zero", "null", "camel_true":
			payload := map[string]any{
				"token":           "fused-sub-bad",
				"id":              "tok_sub_bad",
				"parent_token_id": "tok_root",
			}
			// Populate each anomalous representation of can_delegate/canDelegate.
			switch mode {
			case "true":
				payload["can_delegate"] = true
			case "string_true":
				payload["can_delegate"] = "true"
			case "string_false":
				payload["can_delegate"] = "false"
			case "int_one":
				payload["can_delegate"] = 1
			case "int_zero":
				payload["can_delegate"] = 0
			case "null":
				payload["can_delegate"] = nil
			case "camel_true":
				payload["canDelegate"] = true
			}
			writeJSON(w, http.StatusCreated, payload)
		default:
			writeJSON(w, http.StatusCreated, map[string]any{
				"token":             "fused-sub-ephemeral-secret",
				"id":                "tok_sub_1",
				"parent_token_id":   "tok_root_1",
				"name":              "triage-agent-session-4821",
				"allow":             []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
				"version_pins":      map[string]string{"acme-billing": "1.0.0"},
				"events":            []string{},
				"transports":        []string{"mcp"},
				"expires_at":        "2026-12-28T23:15:00Z",
				"rate_limit_rpm":    20,
				"concurrency_limit": 4,
				"can_delegate":      false,
			})
		}
	}, nil)

	ctx := context.Background()
	minted, err := client.Tokens().CreateSubstitute(ctx, CreateSubstituteTokenRequest{
		Name:        "triage-agent-session-4821",
		Allow:       []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
		VersionPins: map[string]string{"acme-billing": "1.0.0"},
		Events:      []string{},
		Transports:  []RuntimeTransport{TransportMCP},
		Bindings: []SubstituteTokenBinding{
			{
				Service:    "acme-billing",
				AuthName:   "acme_oauth",
				EndUserRef: "cust_42",
				ResourceID: "res_acct_7",
			},
		},
		ExpiresIn:        intPtr(900),
		RateLimitRPM:     intPtr(20),
		ConcurrencyLimit: intPtr(4),
	})
	if err != nil {
		t.Fatalf("CreateSubstitute() failed: %v", err)
	}
	if minted.Token != "fused-sub-ephemeral-secret" || minted.TokenID != "tok_sub_1" || minted.ParentTokenID != "tok_root_1" || minted.CanDelegate != false {
		t.Fatalf("unexpected minted substitute token: %+v", minted)
	}
	// Confirm CreateSubstituteTokenResponse redacts the one-time Token secret across %+v and %#v formatting.
	for _, formatted := range []string{
		fmt.Sprintf("%+v", minted),
		fmt.Sprintf("%#v", minted),
		fmt.Sprintf("%+v", &minted),
		fmt.Sprintf("%#v", &minted),
	} {
		if strings.Contains(formatted, "fused-sub-ephemeral-secret") {
			t.Fatalf("CreateSubstituteTokenResponse formatting leaked token: %s", formatted)
		}
	}
	if minted.VersionPins["acme-billing"] != "1.0.0" || minted.RateLimitRPM == nil || *minted.RateLimitRPM != 20 {
		t.Fatalf("unexpected minted substitute metadata: %+v", minted)
	}

	mu.Lock()
	var wire map[string]any
	_ = json.Unmarshal([]byte((*recorded)[0].bodyText), &wire)
	mu.Unlock()
	if wire["expires_in"] != float64(900) || wire["rate_limit_rpm"] != float64(20) || wire["concurrency_limit"] != float64(4) {
		t.Fatalf("unexpected substitute wire limits: %#v", wire)
	}
	if _, hasEvents := wire["events"]; !hasEvents {
		t.Fatalf("expected explicit empty events array on wire: %#v", wire)
	}

	// Absolute RFC 3339 expiresAt serializes to `expires_at`.
	_, err = client.Tokens().CreateSubstitute(ctx, CreateSubstituteTokenRequest{
		Name:      "absolute-expiry-sub",
		Allow:     []string{"acme-billing:*"},
		ExpiresAt: "2026-12-29T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("CreateSubstitute(expiresAt) failed: %v", err)
	}

	// Depth-2 403 rejection sanitizes raw error text.
	modeMu.Lock()
	responseMode = "forbidden"
	modeMu.Unlock()
	_, err = client.Tokens().CreateSubstitute(ctx, CreateSubstituteTokenRequest{
		Name:  "depth-2",
		Allow: []string{"acme-billing:getInvoice"},
	})
	rtErr := assertRuntimeError(t, err, "token_delegation_forbidden", 403, false, "")
	if strings.Contains(rtErr.Error(), "secret_hash_xyz") {
		t.Fatalf("secret leaked in error: %v", rtErr)
	}

	// Any anomalous server returning non-false can_delegate fails closed.
	for _, badMode := range []string{"true", "string_true", "string_false", "int_one", "int_zero", "null", "camel_true"} {
		modeMu.Lock()
		responseMode = badMode
		modeMu.Unlock()
		_, err = client.Tokens().CreateSubstitute(ctx, CreateSubstituteTokenRequest{
			Name:  "anomalous",
			Allow: []string{"acme-billing:getInvoice"},
		})
		assertRuntimeError(t, err, CodeResponseInvalid, 201, false, "")
	}

	// Local validation errors must fail with zero additional HTTP calls.
	mu.Lock()
	beforeInvalid := len(*recorded)
	mu.Unlock()
	invalidReqs := []CreateSubstituteTokenRequest{
		{Name: "   ", Allow: []string{"a:b"}},
		{Name: "dead", Allow: []string{}, Events: []string{}},
		{Name: "both", Allow: []string{"a:b"}, ExpiresIn: intPtr(60), ExpiresAt: "2026-12-29T00:00:00Z"},
		{Name: "bad-at", Allow: []string{"a:b"}, ExpiresAt: "2026-12-29"},
		{Name: "bad-pin", Allow: []string{"a:b"}, VersionPins: map[string]string{"svc": ""}},
		{Name: "bad-transport", Allow: []string{"a:b"}, Transports: []RuntimeTransport{"graphql"}},
		{Name: "empty-transports", Allow: []string{"a:b"}, Transports: []RuntimeTransport{}},
		{Name: "empty-binding", Allow: []string{"a:b"}, Bindings: []SubstituteTokenBinding{{Service: "svc"}}},
		{Name: "zero-ttl", Allow: []string{"a:b"}, ExpiresIn: intPtr(0)},
		{Name: "neg-rpm", Allow: []string{"a:b"}, RateLimitRPM: intPtr(-1)},
		{Name: "zero-conc", Allow: []string{"a:b"}, ConcurrencyLimit: intPtr(0)},
	}
	for _, badReq := range invalidReqs {
		if _, err := client.Tokens().CreateSubstitute(ctx, badReq); err == nil {
			t.Fatalf("expected local validation error for %+v", badReq)
		}
	}
	mu.Lock()
	afterInvalid := len(*recorded)
	mu.Unlock()
	if afterInvalid != beforeInvalid {
		t.Fatalf("expected zero requests on invalid substitute payloads, got %d", afterInvalid-beforeInvalid)
	}
}

// TestRedirectsBlockedFailClosed confirms 3xx redirects never follow Location and custom http.Client is unmutated.
func TestRedirectsBlockedFailClosed(t *testing.T) {
	var stolenHits atomic.Int32
	var redirectCode atomic.Int32
	redirectCode.Store(http.StatusFound)

	customClient := &http.Client{}
	client, _, _ := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, rec recordedRequest) {
		// Record any erroneous follow-up request to the redirect destination.
		if rec.path == "/stolen" {
			stolenHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"executionId": "exec_bad", "status": "succeeded"})
			return
		}
		w.Header().Set("Location", "/stolen")
		w.WriteHeader(int(redirectCode.Load()))
	}, func(cfg *Config) {
		cfg.HTTPClient = customClient
	})

	// Ensure caller's http.Client was cloned rather than mutated in place.
	if customClient.CheckRedirect != nil {
		t.Fatal("New() mutated caller's *http.Client.CheckRedirect")
	}

	for _, status := range []int{300, 301, 302, 303, 304, 307, 308} {
		redirectCode.Store(int32(status))
		_, err := Call[map[string]any, any](context.Background(), client, "acme:get", map[string]any{})
		assertRuntimeError(t, err, CodeRedirectRejected, status, false, "")
		if !errors.Is(err, ErrRedirectRejected) {
			t.Fatalf("expected errors.Is(err, ErrRedirectRejected) for status %d", status)
		}
	}
	if stolenHits.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times", stolenHits.Load())
	}
}

// TestResponseBoundsAndMediaChecks verifies byte ceilings, JSON media checks, invalid UTF-8, and JSON shape guards.
func TestResponseBoundsAndMediaChecks(t *testing.T) {
	var modeMu sync.Mutex
	mode := "content-length"

	client, _, _ := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, _ recordedRequest) {
		modeMu.Lock()
		current := mode
		modeMu.Unlock()

		// Exercise each oversized, non-JSON, corrupt, and valid +json response fixture.
		switch current {
		case "content-length":
			payload := fmt.Sprintf(`{"executionId":"e1","status":"succeeded","output":"%s"}`, strings.Repeat("a", 500))
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, payload)
		case "chunked-stream":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, `{"executionId":"e1","status":"succeeded","output":"`)
			// Flush the first chunk so HTTP/1.1 switches to chunked transfer encoding without Content-Length.
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = io.WriteString(w, strings.Repeat("b", 300)+`"}`)
		case "non-json-media":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {}\n\n")
		case "text-plus-json":
			w.Header().Set("Content-Type", "text/foo+json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"executionId":"e1","status":"succeeded","output":{}}`)
		case "empty-app-plus-json":
			w.Header().Set("Content-Type", "application/+json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"executionId":"e1","status":"succeeded","output":{}}`)
		case "invalid-json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{broken-json")
		case "invalid-utf8":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{0xff, 0xfe, 0xfd})
		case "array-json":
			writeJSON(w, http.StatusOK, []string{"not", "an", "object"})
		default:
			w.Header().Set("Content-Type", "application/vnd.fused+json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"executionId":"exec_vnd","status":"succeeded","output":{"ok":true}}`)
		}
	}, func(cfg *Config) {
		cfg.MaxResponseBytes = 128
	})

	cases := [][2]string{
		{"content-length", CodeResponseTooLarge},
		{"chunked-stream", CodeResponseTooLarge},
		{"non-json-media", CodeResponseNotJSON},
		{"text-plus-json", CodeResponseNotJSON},
		{"empty-app-plus-json", CodeResponseNotJSON},
		{"invalid-json", CodeResponseInvalid},
		{"invalid-utf8", CodeResponseInvalid},
		{"array-json", CodeResponseInvalid},
	}
	ctx := context.Background()
	for _, tc := range cases {
		modeMu.Lock()
		mode = tc[0]
		modeMu.Unlock()
		_, err := Call[map[string]any, any](ctx, client, "acme:get", map[string]any{})
		assertRuntimeError(t, err, tc[1], 200, false, "")
	}

	modeMu.Lock()
	mode = "valid-plus-json"
	modeMu.Unlock()
	out, err := Call[map[string]any, map[string]bool](ctx, client, "acme:get", map[string]any{})
	if err != nil || !out.Output["ok"] {
		t.Fatalf("expected valid +json output, got %v err=%v", out, err)
	}
}

// TestCancellationTimeoutsAndZeroAutoRetry verifies pre-cancelled, in-flight cancel, slow header/body timeout, and TCP drop.
func TestCancellationTimeoutsAndZeroAutoRetry(t *testing.T) {
	var modeMu sync.Mutex
	mode := "hang-headers"
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	client, recorded, mu := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, _ recordedRequest) {
		modeMu.Lock()
		current := mode
		modeMu.Unlock()

		// Simulate stalled headers, stalled body, or abrupt TCP socket drop.
		switch current {
		case "hang-headers":
			select {
			case <-r.Context().Done():
			case <-release:
			}
		case "hang-body":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"executionId":"exec_slow","status":"succeeded","output":`)
			// Flush partial JSON body so headers arrive immediately before the body stalls.
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		case "drop":
			// Hijack and close the raw TCP connection to simulate an abrupt mid-flight transport drop.
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				// Close immediately only when hijacking succeeds; fall back to ErrAbortHandler otherwise.
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			panic(http.ErrAbortHandler)
		default:
			writeJSON(w, http.StatusOK, map[string]any{"executionId": "exec_ok", "status": "succeeded", "output": map[string]bool{"ok": true}})
		}
	}, func(cfg *Config) {
		cfg.Timeout = 80 * time.Millisecond
	})

	// Pre-cancelled context must fail immediately with zero HTTP requests.
	preCancelled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	_, err := Call[struct{}, any](preCancelled, client, "acme:get", struct{}{})
	assertRuntimeError(t, err, CodeCancelled, 0, false, "")
	mu.Lock()
	countAfterPreCancel := len(*recorded)
	mu.Unlock()
	if countAfterPreCancel != 0 {
		t.Fatalf("expected 0 requests on pre-cancelled context, got %d", countAfterPreCancel)
	}

	// Slow headers time out at client timeout.
	_, err = Call[struct{}, any](context.Background(), client, "acme:get", struct{}{})
	assertRuntimeError(t, err, CodeTimeout, 408, true, "")

	// Slow streaming body after 200 headers times out at per-request timeout.
	modeMu.Lock()
	mode = "hang-body"
	modeMu.Unlock()
	_, err = Call[struct{}, any](context.Background(), client, "acme:get", struct{}{}, WithTimeout(60*time.Millisecond))
	assertRuntimeError(t, err, CodeTimeout, 408, true, "")

	// In-flight caller cancellation maps to non-retryable RUNTIME_CANCELLED.
	modeMu.Lock()
	mode = "hang-headers"
	modeMu.Unlock()
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	_, err = Call[struct{}, any](cancelCtx, client, "acme:get", struct{}{}, WithTimeout(5*time.Second))
	assertRuntimeError(t, err, CodeCancelled, 0, false, "")

	// Idempotency key auto-generation, opt-out, and zero auto-retry on abrupt TCP socket drop.
	modeMu.Lock()
	mode = "ok"
	modeMu.Unlock()
	_, err = Call[struct{}, any](context.Background(), client, "acme:get", struct{}{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, err = Call[struct{}, any](context.Background(), client, "acme:get", struct{}{}, WithoutIdempotency())
	if err != nil {
		t.Fatalf("unexpected error with WithoutIdempotency: %v", err)
	}
	mu.Lock()
	n := len(*recorded)
	autoKey := (*recorded)[n-2].headers.Get("Idempotency-Key")
	omittedKey := (*recorded)[n-1].headers.Get("Idempotency-Key")
	mu.Unlock()
	if !uuidV4Pattern.MatchString(autoKey) {
		t.Fatalf("expected UUIDv4 Idempotency-Key, got %q", autoKey)
	}
	if omittedKey != "" {
		t.Fatalf("expected omitted Idempotency-Key, got %q", omittedKey)
	}

	// Contradictory WithoutIdempotency + WithIdempotencyKey fails locally.
	if _, err := Call[struct{}, any](context.Background(), client, "acme:get", struct{}{}, WithoutIdempotency(), WithIdempotencyKey("bad")); err == nil {
		t.Fatal("expected error when combining WithoutIdempotency and WithIdempotencyKey")
	}

	// Socket drop fails after exactly one attempt with zero auto-retry.
	mu.Lock()
	beforeDrop := len(*recorded)
	mu.Unlock()
	modeMu.Lock()
	mode = "drop"
	modeMu.Unlock()
	_, err = Call[struct{}, any](context.Background(), client, "billing-ops:refundInvoice", struct{}{}, WithTimeout(2*time.Second))
	assertRuntimeError(t, err, CodeNetworkError, 0, true, "")
	mu.Lock()
	afterDrop := len(*recorded)
	mu.Unlock()
	if afterDrop != beforeDrop+1 {
		t.Fatalf("expected exactly 1 attempt on ambiguous network failure, got %d", afterDrop-beforeDrop)
	}
}

// TestSanitizedErrorsAndConcurrency verifies upstream error sanitization and race-free concurrent calls.
func TestSanitizedErrorsAndConcurrency(t *testing.T) {
	var modeMu sync.Mutex
	mode := "http-secret"

	client, _, _ := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, _ recordedRequest) {
		modeMu.Lock()
		current := mode
		modeMu.Unlock()

		// Serve distinct sanitized-error cases plus a clean concurrent success mode.
		switch current {
		case "http-secret":
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": map[string]any{
					"code":        "operation_not_allowed",
					"message":     "Bearer secret_leak_abc allowlist=[acme-billing:createRefund]",
					"executionId": "exec_denied_1",
				},
			})
		case "http-unsafe-code":
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": map[string]any{"code": "provider failed bearer=super_secret_token"},
			})
		case "http-html-502":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "<html><body>Upstream secret_proxy_dump</body></html>")
		case "http-429":
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": map[string]any{"code": "rate_limit_exceeded"},
			})
		case "failed-receipt":
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_fail_9",
				"status":      "failed",
				"statusCode":  503,
				"error": map[string]any{
					"code":      "provider_unavailable",
					"message":   "RAW_PROVIDER_BODY_SECRET",
					"retryable": true,
				},
			})
		case "succeeded-with-error":
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_conflict_10",
				"status":      "succeeded",
				"output":      map[string]bool{"ok": true},
				"error":       map[string]any{"code": "post_validation_failed"},
			})
		default:
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_concurrent_1",
				"status":      "succeeded",
				"output":      map[string]bool{"ok": true},
			})
		}
	}, nil)

	ctx := context.Background()
	_, err := Call[struct{}, any](ctx, client, "acme:refund", struct{}{})
	rtErr := assertRuntimeError(t, err, "operation_not_allowed", 403, false, "exec_denied_1")
	if strings.Contains(rtErr.Error(), "secret_leak_abc") || strings.Contains(rtErr.Error(), "allowlist") {
		t.Fatalf("error leaked secret/allowlist: %v", rtErr)
	}

	modeMu.Lock()
	mode = "http-unsafe-code"
	modeMu.Unlock()
	_, err = Call[struct{}, any](ctx, client, "acme:get", struct{}{})
	rtErr = assertRuntimeError(t, err, "HTTP_500", 500, false, "")
	if strings.Contains(rtErr.Error(), "super_secret_token") {
		t.Fatalf("error leaked unsafe code text: %v", rtErr)
	}

	modeMu.Lock()
	mode = "http-html-502"
	modeMu.Unlock()
	_, err = Call[struct{}, any](ctx, client, "acme:get", struct{}{})
	rtErr = assertRuntimeError(t, err, "HTTP_502", 502, true, "")
	if strings.Contains(rtErr.Error(), "secret_proxy_dump") {
		t.Fatalf("error leaked HTML dump: %v", rtErr)
	}

	modeMu.Lock()
	mode = "http-429"
	modeMu.Unlock()
	_, err = Call[struct{}, any](ctx, client, "acme:get", struct{}{})
	assertRuntimeError(t, err, "rate_limit_exceeded", 429, true, "")

	modeMu.Lock()
	mode = "failed-receipt"
	modeMu.Unlock()
	failedRes, err := Call[struct{}, any](ctx, client, "acme:get", struct{}{})
	if err != nil || failedRes.Status != StatusFailed || failedRes.Error == nil || failedRes.Error.Code != "provider_unavailable" || failedRes.StatusCode == nil || *failedRes.StatusCode != 503 || failedRes.Error.Retryable == nil || !*failedRes.Error.Retryable {
		t.Fatalf("unexpected failed receipt: %+v err=%v", failedRes, err)
	}

	modeMu.Lock()
	mode = "succeeded-with-error"
	modeMu.Unlock()
	_, err = Call[struct{}, any](ctx, client, "acme:get", struct{}{})
	assertRuntimeError(t, err, "post_validation_failed", 500, false, "exec_conflict_10")

	// Exercise concurrent goroutines sharing a single Client to verify -race safety.
	modeMu.Lock()
	mode = "concurrent-ok"
	modeMu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, callErr := Call[map[string]any, map[string]bool](ctx, client, "acme:ping", map[string]any{"n": 1})
			if callErr != nil || !res.Output["ok"] {
				t.Errorf("concurrent Call failed: res=%v err=%v", res, callErr)
			}
		}()
	}
	wg.Wait()
}

// TestConstructionValidation verifies invalid tokens, timeouts, and response ceilings fail at New().
func TestConstructionValidation(t *testing.T) {
	if _, err := New(Config{EngineURL: "http://remote.example", Token: "tok"}); err == nil {
		t.Fatal("expected HTTPS error for remote HTTP origin")
	}
	for _, badToken := range []string{"", "tok\r\nEvil: 1", "tok space", "tok-café", strings.Repeat("x", maxTokenBytes+1)} {
		if _, err := New(Config{EngineURL: "https://engine.example", Token: badToken}); err == nil {
			t.Fatalf("expected token error for %q", badToken)
		}
	}
	if _, err := New(Config{EngineURL: "https://engine.example", Token: "tok", Timeout: -1}); err == nil {
		t.Fatal("expected negative timeout error")
	}
	if _, err := New(Config{EngineURL: "https://engine.example", Token: "tok", Timeout: maxTimeout + time.Second}); err == nil {
		t.Fatal("expected excessive timeout error")
	}
	if _, err := New(Config{EngineURL: "https://engine.example", Token: "tok", MaxResponseBytes: -1}); err == nil {
		t.Fatal("expected negative MaxResponseBytes error")
	}
	if _, err := New(Config{EngineURL: "https://engine.example", Token: "tok", MaxResponseBytes: maxResponseBytesLimit + 1}); err == nil {
		t.Fatal("expected excessive MaxResponseBytes error")
	}
}

// TestInputBoundsNilGuardsAndOversizedErrors verifies local option/input bounds, nil guards, typed execution helpers, and >64 KiB error fallback.
func TestInputBoundsNilGuardsAndOversizedErrors(t *testing.T) {
	type execPayload struct {
		RefundID string `json:"refundId"`
	}

	client, recorded, mu := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, rec recordedRequest) {
		// Handle GET typed execution lookup route.
		if rec.method == http.MethodGet && rec.path == "/v1/executions/exec_typed_1" {
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_typed_1",
				"status":      "succeeded",
				"output":      map[string]string{"refundId": "ref_typed_1"},
			})
			return
		}
		// Handle POST typed execution rerun route.
		if rec.method == http.MethodPost && rec.path == "/v1/executions/exec_typed_1/rerun" {
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_typed_1",
				"status":      "succeeded",
				"output":      map[string]string{"refundId": "ref_typed_2"},
			})
			return
		}
		var body map[string]any
		_ = json.Unmarshal([]byte(rec.bodyText), &body)
		// Emit an oversized >64 KiB 500 error body to confirm bounded error reading falls back to HTTP_500.
		if body["operation"] == "acme:hugeError" {
			huge := strings.Repeat("x", 70*1024)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(huge)))
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, huge)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"executionId": "exec_bounds_1", "status": "succeeded", "output": map[string]bool{"ok": true}})
	}, nil)

	ctx := context.Background()
	// Guard nil clients and nil contexts without panicking.
	var nilClient *Client
	if _, err := Call[struct{}, any](ctx, nilClient, "acme:ping", struct{}{}); err == nil {
		t.Fatal("expected error for nil Client")
	}
	if _, err := client.CallRaw(nil, "acme:ping", nil); err == nil {
		t.Fatal("expected error for nil context")
	}

	// Reject oversized input, NaN input, bad waitSeconds, bad async arity, zero timeout, and invalid pagination locally.
	if _, err := Call[map[string]string, any](ctx, client, "acme:big", map[string]string{"blob": strings.Repeat("a", maxInputBytes+16)}); err == nil {
		t.Fatal("expected error for oversized operation input")
	}
	if _, err := Call[map[string]float64, any](ctx, client, "acme:nan", map[string]float64{"v": math.NaN()}); err == nil {
		t.Fatal("expected error for NaN operation input")
	}
	if _, err := Call[struct{}, any](ctx, client, "acme:wait", struct{}{}, WithWaitSeconds(-1)); err == nil {
		t.Fatal("expected error for negative waitSeconds")
	}
	if _, err := Call[struct{}, any](ctx, client, "acme:wait", struct{}{}, WithWaitSeconds(31)); err == nil {
		t.Fatal("expected error for waitSeconds > 30")
	}
	if _, err := Call[struct{}, any](ctx, client, "acme:async", struct{}{}, WithAsync(true, false)); err == nil {
		t.Fatal("expected error for multi-arg WithAsync")
	}
	if _, err := Call[struct{}, any](ctx, client, "acme:timeout", struct{}{}, WithTimeout(0)); err == nil {
		t.Fatal("expected error for zero WithTimeout")
	}
	if _, err := Call[struct{}, any](ctx, client, "acme:page", struct{}{}, WithPagination(Pagination{MaxPages: 0})); err == nil {
		t.Fatal("expected error for zero MaxPages")
	}
	// Reject invalid UTF-8 strings locally across operations and selectors.
	if _, err := Call[struct{}, any](ctx, client, "acme:\xffbad", struct{}{}); err == nil {
		t.Fatal("expected error for invalid UTF-8 operation")
	}
	if _, err := Call[struct{}, any](ctx, client, "acme:ok", struct{}{}, WithSelector(Selector{EndUserRef: "user_\xff"})); err == nil {
		t.Fatal("expected error for invalid UTF-8 selector")
	}
	mu.Lock()
	localOnlyCount := len(*recorded)
	mu.Unlock()
	if localOnlyCount != 0 {
		t.Fatalf("expected 0 HTTP requests for local validation failures, got %d", localOnlyCount)
	}

	// Empty Selector{} must omit `selector` on the wire.
	if _, err := Call[struct{}, map[string]bool](ctx, client, "acme:emptySel", struct{}{}, WithSelector(Selector{})); err != nil {
		t.Fatalf("empty selector call failed: %v", err)
	}
	mu.Lock()
	if strings.Contains((*recorded)[0].bodyText, `"selector"`) {
		t.Fatalf("expected empty selector omitted on wire, got %s", (*recorded)[0].bodyText)
	}
	mu.Unlock()

	// Oversized 500 error body falls back cleanly to HTTP_500.
	_, err := Call[struct{}, any](ctx, client, "acme:hugeError", struct{}{})
	assertRuntimeError(t, err, "HTTP_500", 500, false, "")

	// Generic GetExecution and RerunExecution decode typed receipt outputs cleanly.
	gotExec, err := GetExecution[execPayload](ctx, client, "exec_typed_1")
	if err != nil || gotExec.Output.RefundID != "ref_typed_1" {
		t.Fatalf("GetExecution failed: %+v err=%v", gotExec, err)
	}
	rerunExec, err := RerunExecution[execPayload](ctx, client, "exec_typed_1")
	if err != nil || rerunExec.Output.RefundID != "ref_typed_2" {
		t.Fatalf("RerunExecution failed: %+v err=%v", rerunExec, err)
	}
}

// TestReadOptionalIntPtrBoundaries verifies exact 64-bit integer parsing and overflow rejection in readOptionalIntPtr.
func TestReadOptionalIntPtrBoundaries(t *testing.T) {
	// Reject 2^63 (9223372036854775808), float/scientific 2^63, underflow, and fractional numbers without wrapping.
	nilCases := []string{
		"9223372036854775808",
		"9223372036854775808.0",
		"9.223372036854776e18",
		"-9223372036854775809",
		"1.5",
		`"42"`,
		"true",
		"null",
	}
	for _, rawNum := range nilCases {
		got := readOptionalIntPtr(map[string]json.RawMessage{"attempt": json.RawMessage(rawNum)}, "attempt", "")
		// Out-of-range or non-integer tokens must yield nil rather than overflowing to negative ints.
		if got != nil {
			t.Fatalf("readOptionalIntPtr(%s) = %d, want nil", rawNum, *got)
		}
	}

	// Accept exact MaxInt, MinInt, whole-number floats, and integer scientific notation accurately.
	validCases := []struct {
		raw  string
		want int
	}{
		{fmt.Sprintf("%d", math.MaxInt), math.MaxInt},
		{fmt.Sprintf("%d", math.MinInt), math.MinInt},
		{"0", 0},
		{"20.0", 20},
		{"1e2", 100},
	}
	for _, tc := range validCases {
		got := readOptionalIntPtr(map[string]json.RawMessage{"attempt": json.RawMessage(tc.raw)}, "attempt", "")
		// Exact representable integers and whole-number floats must decode without precision loss.
		if got == nil || *got != tc.want {
			t.Fatalf("readOptionalIntPtr(%s) = %v, want %d", tc.raw, got, tc.want)
		}
	}
}

// TestInBandActionRequiredAndConnectHelpers verifies status="action_required" receipts on Call,
// Selector.ReturnURL wire encoding, unsafe authorize_url rejection, and Connect().Start / Connect().Status.
func TestInBandActionRequiredAndConnectHelpers(t *testing.T) {
	var modeMu sync.Mutex
	mode := "action_required"

	client, recorded, mu := startMockEngine(t, func(w http.ResponseWriter, r *http.Request, rec recordedRequest) {
		modeMu.Lock()
		current := mode
		modeMu.Unlock()

		// Serve action_required receipts on POST /v1/execute.
		if rec.path == "/v1/execute" {
			if current == "unsafe_url" {
				writeJSON(w, http.StatusOK, map[string]any{
					"execution_id": "exec_bad_url",
					"status":       "action_required",
					"action_required": map[string]any{
						"type":          "oauth_connect",
						"reason":        "connection_required",
						"service":       "github",
						"authorize_url": "javascript:alert(1)",
						"expires_at":    "2026-12-31T22:15:00Z",
					},
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"execution_id": "exec_oauth_go_1",
				"operation":    "github:listRepos",
				"kind":         "service",
				"status":       "action_required",
				"status_code":  409,
				"read_handle":  "fused-rh-go-1",
				"action_required": map[string]any{
					"type":          "oauth_connect",
					"reason":        "connection_required",
					"service":       "github",
					"auth_name":     "github_oauth",
					"authorize_url": "https://engine.example/connect/start?session=go1",
					"expires_at":    "2026-12-31T22:15:00Z",
				},
				"error": map[string]any{
					"code":      "connection_required",
					"message":   "End user must connect github before continuing.",
					"retryable": true,
				},
			})
			return
		}
		// Serve explicit POST /v1/connect/sessions.
		if rec.path == "/v1/connect/sessions" {
			writeJSON(w, http.StatusOK, map[string]any{
				"service":       "github",
				"auth_name":     "github_oauth",
				"authorize_url": "https://engine.example/connect/start?session=go2",
				"expires_at":    "2026-12-31T22:20:00Z",
			})
			return
		}
		// Serve explicit GET /v1/connect/status.
		if strings.HasPrefix(rec.path, "/v1/connect/status") {
			writeJSON(w, http.StatusOK, map[string]any{
				"service":      "github",
				"end_user_ref": "user_42",
				"connected":    true,
				"status":       "connected",
				"auth_name":    "github_oauth",
			})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "not_found"}})
	}, nil)

	ctx := context.Background()
	receipt, err := Call[struct{}, map[string]any](
		ctx,
		client,
		"github:listRepos",
		struct{}{},
		WithSelector(Selector{EndUserRef: "user_42", ReturnURL: "https://app.example/connected"}),
	)
	if err != nil {
		t.Fatalf("Call(action_required) failed: %v", err)
	}
	if receipt.Status != StatusActionRequired || receipt.ReadHandle != "fused-rh-go-1" || receipt.ActionRequired == nil {
		t.Fatalf("unexpected action_required receipt: %+v", receipt)
	}
	if receipt.ActionRequired.AuthorizeURL != "https://engine.example/connect/start?session=go1" || receipt.ActionRequired.Service != "github" {
		t.Fatalf("unexpected action_required metadata: %+v", receipt.ActionRequired)
	}
	if receipt.Error == nil || receipt.Error.Code != "connection_required" || receipt.Error.Message != "End user must connect github before continuing." {
		t.Fatalf("unexpected receipt error metadata: %+v", receipt.Error)
	}
	mu.Lock()
	firstBody := (*recorded)[0].bodyText
	mu.Unlock()
	if !strings.Contains(firstBody, `"return_url":"https://app.example/connected"`) {
		t.Fatalf("expected return_url in selector wire body, got %s", firstBody)
	}

	// Non-HTTP(S) authorize_url fails closed.
	modeMu.Lock()
	mode = "unsafe_url"
	modeMu.Unlock()
	_, err = Call[struct{}, any](ctx, client, "github:listRepos", struct{}{})
	assertRuntimeError(t, err, CodeResponseInvalid, 200, false, "exec_bad_url")

	// Connect().Start and Connect().Status work cleanly with typed structs.
	started, err := client.Connect().Start(ctx, ConnectStartRequest{
		Service:    "github",
		EndUserRef: "user_42",
		AuthName:   "github_oauth",
		ReturnURL:  "https://app.example/done",
		Scopes:     []string{"repo"},
	})
	if err != nil || started.AuthorizeURL != "https://engine.example/connect/start?session=go2" || started.AuthName != "github_oauth" {
		t.Fatalf("Connect().Start failed: %+v err=%v", started, err)
	}
	status, err := client.Connect().Status(ctx, ConnectStatusRequest{
		Service:    "github",
		EndUserRef: "user_42",
		AuthName:   "github_oauth",
	})
	if err != nil || !status.Connected || status.Status != "connected" || status.AuthName != "github_oauth" {
		t.Fatalf("Connect().Status failed: %+v err=%v", status, err)
	}
}
