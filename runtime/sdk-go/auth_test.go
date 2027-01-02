package fused

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// roundTripFunc adapts an ordinary function into an http.RoundTripper for adapter tests.
type roundTripFunc func(req *http.Request) (*http.Response, error)

// RoundTrip executes the underlying test transport function.
func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// makeTestExchangeResponse constructs a canonical POST /v1/tokens/exchange JSON payload.
func makeTestExchangeResponse(token string, expiresIn int, extra map[string]any) map[string]any {
	resp := map[string]any{
		"access_token":      token,
		"issued_token_type": "urn:fused:params:oauth:token-type:execution_token",
		"token_type":        "Bearer",
		"expires_in":        expiresIn,
		"expires_at":        "2026-12-29T05:00:00Z",
		"scope":             "acme-billing:getInvoice",
		"token_id":          "tok_mint_1",
		"grant_id":          "grant_1",
		"grant_rev":         4,
		"principal_id":      "prn_1",
		"can_delegate":      false,
	}
	for k, v := range extra {
		resp[k] = v
	}
	return resp
}

// TestMutualExclusionAndRedaction verifies Token/Auth exclusivity, upfront validation, and secret redaction.
func TestMutualExclusionAndRedaction(t *testing.T) {
	provider := OIDC(OIDCConfig{
		Grant:      "checkout-backend",
		Assertion:  Custom(func(context.Context, string) (string, error) { return "eyJ.sub.sig", nil }),
		ActorToken: "eyJ.super-secret-actor.sig",
	})

	// Reject supplying both Token and Auth simultaneously.
	if _, err := New(Config{EngineURL: "https://engine.example", Token: "fused-tok-1", Auth: provider}); err == nil {
		t.Fatal("expected error when both Token and Auth are configured")
	}
	// Reject supplying neither Token nor Auth.
	if _, err := New(Config{EngineURL: "https://engine.example"}); err == nil {
		t.Fatal("expected error when neither Token nor Auth is configured")
	}
	// Reject invalid OIDC configurations upfront during New().
	if _, err := New(Config{EngineURL: "https://engine.example", Auth: OIDC(OIDCConfig{Grant: ""})}); err == nil {
		t.Fatal("expected error for empty OIDC Grant")
	}
	if _, err := New(Config{
		EngineURL: "https://engine.example",
		Auth: OIDC(OIDCConfig{
			Grant:          "checkout-backend",
			ActorToken:     "eyJ.static.sig",
			ActorTokenFunc: func(context.Context) (string, error) { return "eyJ.fn.sig", nil },
		}),
	}); err == nil {
		t.Fatal("expected error when both ActorToken and ActorTokenFunc are configured")
	}
	if _, err := New(Config{
		EngineURL: "https://engine.example",
		Auth:      CLIDevAuth(CLIDevAuthConfig{Grant: "--inject"}),
	}); err == nil {
		t.Fatal("expected error for leading-hyphen CLIDevAuth Grant")
	}
	if _, err := New(Config{
		EngineURL: "http://127.0.0.1:28081",
		Auth:      CLIDevAuth(CLIDevAuthConfig{Grant: "checkout-backend", BinaryPath: "-evil"}),
	}); err == nil {
		t.Fatal("expected error for leading-hyphen CLIDevAuth BinaryPath")
	}

	// Fail closed at bind time when CLIDevAuth is combined with Narrow or ActorToken/ActorTokenFunc.
	if _, err := New(Config{
		EngineURL: "http://127.0.0.1:28081",
		Auth: OIDC(OIDCConfig{
			Grant:     "checkout-backend",
			Assertion: CLIDevAuth(CLIDevAuthConfig{}),
			Narrow:    &NarrowConfig{Allow: []string{"acme-billing:getInvoice"}},
		}),
	}); err == nil {
		t.Fatal("expected CLIDevAuth paired with Narrow to fail closed at bind time")
	}
	if _, err := New(Config{
		EngineURL: "http://127.0.0.1:28081",
		Auth: OIDC(OIDCConfig{
			Grant:      "checkout-backend",
			Assertion:  CLIDevAuth(CLIDevAuthConfig{}),
			ActorToken: "eyJ.end-user.sig",
		}),
	}); err == nil {
		t.Fatal("expected CLIDevAuth paired with ActorToken to fail closed at bind time")
	}
	if _, err := New(Config{
		EngineURL: "http://127.0.0.1:28081",
		Auth: OIDC(OIDCConfig{
			Grant:          "checkout-backend",
			Assertion:      CLIDevAuth(CLIDevAuthConfig{}),
			ActorTokenFunc: func(context.Context) (string, error) { return "eyJ.end-user.sig", nil },
		}),
	}); err == nil {
		t.Fatal("expected CLIDevAuth paired with ActorTokenFunc to fail closed at bind time")
	}

	// Reject CLIDevAuth on non-loopback HTTPS origins when FUSED_ALLOW_CLI_DEV_AUTH is unset.
	t.Setenv(allowCLIDevAuthEnvVar, "")
	if _, err := New(Config{
		EngineURL: "https://engine.example",
		Auth:      CLIDevAuth(CLIDevAuthConfig{Grant: "checkout-backend"}),
	}); err == nil {
		t.Fatal("expected CLIDevAuth to fail closed for non-loopback origin without env opt-in")
	}
	if _, err := New(Config{
		EngineURL: "https://engine.example",
		Auth: OIDC(OIDCConfig{
			Grant:     "checkout-backend",
			Assertion: CLIDevAuth(CLIDevAuthConfig{}),
		}),
	}); err == nil {
		t.Fatal("expected wrapped CLIDevAuth to fail closed for non-loopback origin without env opt-in")
	}

	// Verify secret redaction across String() and GoString() on Config, OIDCConfig, MintTokenRequest, MintedToken, and Client.
	cfg := Config{EngineURL: "https://engine.example", Token: "fused-secret-tok", Auth: provider}
	oidcCfg := OIDCConfig{Grant: "checkout-backend", ActorToken: "eyJ.secret-actor.sig"}
	mintReq := MintTokenRequest{Grant: "checkout-backend", ActorToken: "eyJ.secret-mint-actor.sig"}
	minted := MintedToken{AccessToken: "eyJ.secret-access-jwt.sig", TokenType: "Bearer", ExpiresIn: 300}
	client, err := New(Config{EngineURL: "https://engine.example", Auth: provider})
	if err != nil {
		t.Fatalf("unexpected New error: %v", err)
	}

	formatted := strings.Join([]string{
		fmt.Sprintf("%s %v %+v %#v", cfg, cfg, cfg, cfg),
		fmt.Sprintf("%s %v %+v %#v", oidcCfg, oidcCfg, oidcCfg, oidcCfg),
		fmt.Sprintf("%s %v %+v %#v", mintReq, mintReq, mintReq, mintReq),
		fmt.Sprintf("%s %v %+v %#v", minted, minted, minted, minted),
		fmt.Sprintf("%s %v %+v %#v", client, client, client, client),
		fmt.Sprintf("%s %v %+v %#v", provider, provider, provider, provider),
	}, "\n")
	for _, secret := range []string{
		"fused-secret-tok",
		"eyJ.super-secret-actor.sig",
		"eyJ.secret-actor.sig",
		"eyJ.secret-mint-actor.sig",
		"eyJ.secret-access-jwt.sig",
	} {
		// Fail if any credential material survives into formatted strings.
		if strings.Contains(formatted, secret) {
			t.Fatalf("formatted output leaked secret %q:\n%s", secret, formatted)
		}
	}
}

// TestOIDCWireContractAndNarrowing verifies exact POST /v1/tokens/exchange JSON payloads and audience defaults.
func TestOIDCWireContractAndNarrowing(t *testing.T) {
	var mu sync.Mutex
	var audiences []string
	var exchangeBodies []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Record unauthenticated exchange payloads strictly.
		if r.Method == http.MethodPost && r.URL.Path == "/v1/tokens/exchange" {
			if r.Header.Get("Authorization") != "" {
				t.Errorf("expected no Authorization header on /v1/tokens/exchange, got %q", r.Header.Get("Authorization"))
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("failed to decode exchange JSON: %v", err)
			}
			mu.Lock()
			exchangeBodies = append(exchangeBodies, body)
			mu.Unlock()
			writeJSON(w, http.StatusOK, makeTestExchangeResponse("eyJ.minted-wire.sig", 300, nil))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/execute" {
			if r.Header.Get("Authorization") != "Bearer eyJ.minted-wire.sig" {
				t.Errorf("unexpected execute auth header: %q", r.Header.Get("Authorization"))
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_wire_1",
				"status":      "succeeded",
				"output":      map[string]bool{"ok": true},
			})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "not_found"}})
	}))
	t.Cleanup(srv.Close)

	// 1. Un-narrowed exchange omits every optional narrowing key and defaults audience to normalized origin.
	simpleClient, err := New(Config{
		EngineURL: srv.URL + "/",
		Auth: OIDC(OIDCConfig{
			Grant: "checkout-backend",
			Assertion: Custom(func(_ context.Context, aud string) (string, error) {
				mu.Lock()
				audiences = append(audiences, aud)
				mu.Unlock()
				return "eyJ.wk-1.sig", nil
			}),
		}),
	})
	if err != nil {
		t.Fatalf("New simpleClient failed: %v", err)
	}
	if _, err := Call[struct{}, map[string]bool](context.Background(), simpleClient, "acme:ping", struct{}{}); err != nil {
		t.Fatalf("Call failed: %v", err)
	}

	// 2. Narrowed exchange sends exact snake_case fields, dynamic actor_token, and explicit audience override.
	narrowClient, err := New(Config{
		EngineURL: srv.URL,
		Auth: OIDC(OIDCConfig{
			Grant:    "support-triage-agent",
			Audience: "api://custom-aud",
			Assertion: Custom(func(_ context.Context, aud string) (string, error) {
				mu.Lock()
				audiences = append(audiences, aud)
				mu.Unlock()
				return "eyJ.wk-2.sig", nil
			}),
			ActorTokenFunc: func(context.Context) (string, error) { return "eyJ.actor-2.sig", nil },
			Narrow: &NarrowConfig{
				Name:             "triage-go-1",
				Allow:            []string{"acme-billing:getInvoice"},
				VersionPins:      map[string]string{"acme-billing": "1.0.0"},
				Events:           []string{},
				Transports:       []RuntimeTransport{TransportRuntime},
				Bindings:         []ExchangeTokenBinding{{Service: "acme-billing", AuthName: "acme_oauth", ResourceID: "r1"}},
				ExpiresIn:        intPtr(180),
				RateLimitRPM:     intPtr(20),
				ConcurrencyLimit: intPtr(4),
			},
		}),
	})
	if err != nil {
		t.Fatalf("New narrowClient failed: %v", err)
	}
	if _, err := Call[struct{}, map[string]bool](context.Background(), narrowClient, "acme:ping", struct{}{}); err != nil {
		t.Fatalf("narrow Call failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(audiences) != 2 || audiences[0] != srv.URL || audiences[1] != "api://custom-aud" {
		t.Fatalf("unexpected audiences: %v", audiences)
	}
	if len(exchangeBodies[0]) != 2 || exchangeBodies[0]["grant"] != "checkout-backend" || exchangeBodies[0]["subject_token"] != "eyJ.wk-1.sig" {
		t.Fatalf("un-narrowed exchange body must omit optional fields, got %#v", exchangeBodies[0])
	}
	if exchangeBodies[1]["actor_token"] != "eyJ.actor-2.sig" || exchangeBodies[1]["name"] != "triage-go-1" {
		t.Fatalf("narrowed exchange body mismatch: %#v", exchangeBodies[1])
	}
	if eventsRaw, ok := exchangeBodies[1]["events"].([]any); !ok || len(eventsRaw) != 0 {
		t.Fatalf("expected explicit empty events array on wire, got %#v", exchangeBodies[1]["events"])
	}
}

// TestSingleflight100ConcurrentCalls verifies 100 concurrent goroutines coalesce to strictly 1 exchange.
func TestSingleflight100ConcurrentCalls(t *testing.T) {
	var assertionCalls atomic.Int32
	var exchangeCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tokens/exchange" {
			exchangeCalls.Add(1)
			time.Sleep(25 * time.Millisecond)
			writeJSON(w, http.StatusOK, makeTestExchangeResponse("eyJ.go-coalesced.sig", 300, nil))
			return
		}
		if r.URL.Path == "/v1/execute" {
			if r.Header.Get("Authorization") != "Bearer eyJ.go-coalesced.sig" {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": "invalid_execution_token"}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_sf",
				"status":      "succeeded",
				"output":      map[string]bool{"ok": true},
			})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "not_found"}})
	}))
	t.Cleanup(srv.Close)

	client, err := New(Config{
		EngineURL: srv.URL,
		Auth: OIDC(OIDCConfig{
			Grant: "checkout-backend",
			Assertion: Custom(func(context.Context, string) (string, error) {
				assertionCalls.Add(1)
				time.Sleep(15 * time.Millisecond)
				return "eyJ.sf-assert.sig", nil
			}),
		}),
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	const n = 100
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, callErr := Call[struct{}, map[string]bool](context.Background(), client, "acme:ping", struct{}{})
			if callErr != nil {
				errCh <- callErr
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for callErr := range errCh {
		t.Fatalf("concurrent call failed: %v", callErr)
	}
	if got := assertionCalls.Load(); got != 1 {
		t.Fatalf("assertion calls = %d, want 1", got)
	}
	if got := exchangeCalls.Load(); got != 1 {
		t.Fatalf("exchange calls = %d, want 1", got)
	}
}

// TestProactiveRefreshHardFloorMintAnd401Recovery verifies monotonic proactive refresh, MintToken isolation, and 1x 401 recovery.
func TestProactiveRefreshHardFloorMintAnd401Recovery(t *testing.T) {
	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 12, 29, 5, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}

	var stateMu sync.Mutex
	exchangeCount := 0
	runtimeAttempts := 0
	validTokens := make(map[string]bool)
	force401 := false
	bgStarted := make(chan struct{})
	releaseBG := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Handle POST /v1/tokens/exchange with deterministic gate on exchange #2 for background refresh verification.
		if r.URL.Path == "/v1/tokens/exchange" {
			stateMu.Lock()
			exchangeCount++
			current := exchangeCount
			stateMu.Unlock()
			if current == 2 {
				close(bgStarted)
				<-releaseBG
			}
			issued := fmt.Sprintf("eyJ.go-tok-%d.sig", current)
			stateMu.Lock()
			validTokens[issued] = true
			stateMu.Unlock()
			writeJSON(w, http.StatusOK, makeTestExchangeResponse(issued, 300, map[string]any{
				"token_id": fmt.Sprintf("tok_id_%d", current),
			}))
			return
		}

		stateMu.Lock()
		runtimeAttempts++
		presented := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		isAllowed := strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") && validTokens[presented]
		rejectAll := force401
		stateMu.Unlock()
		if rejectAll || !isAllowed {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": "invalid_execution_token"}})
			return
		}
		switch {
		case r.URL.Path == "/v1/execute":
			writeJSON(w, http.StatusOK, map[string]any{
				"executionId": "exec_1",
				"status":      "succeeded",
				"output": map[string]string{
					"auth": r.Header.Get("Authorization"),
					"idem": r.Header.Get("Idempotency-Key"),
				},
			})
		case r.URL.Path == "/v1/catalog":
			writeJSON(w, http.StatusOK, map[string]any{"operations": []any{}, "events": []any{}})
		case r.URL.Path == "/v1/executions/exec_1":
			writeJSON(w, http.StatusOK, map[string]any{"executionId": "exec_1", "status": "succeeded"})
		case r.URL.Path == "/v1/executions/exec_1/rerun":
			writeJSON(w, http.StatusOK, map[string]any{"executionId": "exec_1", "status": "succeeded", "attempt": 2})
		case strings.HasPrefix(r.URL.Path, "/v1/events/stream"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": connected\n\nid: ev_1\nevent: invoice.paid\ndata: {\"ok\":true}\n\n")
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "not_found"}})
		}
	}))
	t.Cleanup(srv.Close)

	client, err := newClientWithClock(Config{
		EngineURL: srv.URL,
		Auth: OIDC(OIDCConfig{
			Grant:     "checkout-backend",
			Assertion: Custom(func(context.Context, string) (string, error) { return "eyJ.assert.sig", nil }),
		}),
	}, nowFn)
	if err != nil {
		t.Fatalf("newClientWithClock failed: %v", err)
	}

	ctx := context.Background()
	// 1. Cold start: ttl=300s => refreshLead=60s, hardFloor=10s.
	out1, err := Call[struct{}, map[string]string](ctx, client, "acme:ping", struct{}{})
	if err != nil || out1.Output["auth"] != "Bearer eyJ.go-tok-1.sig" {
		t.Fatalf("cold start Call failed: out=%v err=%v", out1, err)
	}

	// 2. Remaining=100s (> 60s refreshLead): returns cached token immediately with zero new exchanges.
	advance(200 * time.Second)
	out2, err := Call[struct{}, map[string]string](ctx, client, "acme:ping", struct{}{})
	if err != nil || out2.Output["auth"] != "Bearer eyJ.go-tok-1.sig" {
		t.Fatalf("cached Call failed: out=%v err=%v", out2, err)
	}

	// 3. Remaining=30s (10s < 30s <= 60s): returns go-tok-1 immediately while background exchange #2 is blocked!
	advance(70 * time.Second)
	out3, err := Call[struct{}, map[string]string](ctx, client, "acme:ping", struct{}{})
	if err != nil || out3.Output["auth"] != "Bearer eyJ.go-tok-1.sig" {
		t.Fatalf("proactive window Call failed: out=%v err=%v", out3, err)
	}
	select {
	case <-bgStarted:
	case <-time.After(time.Second):
		t.Fatal("expected background proactive refresh to start")
	}
	close(releaseBG)

	// Poll briefly until background goroutine installs go-tok-2 into cache.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		outCheck, checkErr := Call[struct{}, map[string]string](ctx, client, "acme:ping", struct{}{})
		if checkErr == nil && outCheck.Output["auth"] == "Bearer eyJ.go-tok-2.sig" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	out4, err := Call[struct{}, map[string]string](ctx, client, "acme:ping", struct{}{})
	if err != nil || out4.Output["auth"] != "Bearer eyJ.go-tok-2.sig" {
		t.Fatalf("expected refreshed go-tok-2 after background refresh, got out=%v err=%v", out4, err)
	}

	// 4. Hard-floor expiry (remaining=5s <= 10s): blocks synchronously and mints go-tok-3.
	advance(295 * time.Second)
	out5, err := Call[struct{}, map[string]string](ctx, client, "acme:ping", struct{}{})
	if err != nil || out5.Output["auth"] != "Bearer eyJ.go-tok-3.sig" {
		t.Fatalf("hard-floor Call failed: out=%v err=%v", out5, err)
	}

	// 5. One-off MintToken() does NOT mutate cached go-tok-3.
	minted, err := client.MintToken(ctx, MintTokenRequest{
		Allow:      []string{"acme:read"},
		Transports: []RuntimeTransport{TransportMCP},
		ActorToken: "eyJ.user-42.sig",
		ExpiresIn:  intPtr(120),
	})
	if err != nil || minted.AccessToken != "eyJ.go-tok-4.sig" || minted.TokenID != "tok_id_4" {
		t.Fatalf("MintToken failed: %+v err=%v", minted, err)
	}
	out6, err := Call[struct{}, map[string]string](ctx, client, "acme:ping", struct{}{})
	if err != nil || out6.Output["auth"] != "Bearer eyJ.go-tok-3.sig" {
		t.Fatalf("expected cached token to remain go-tok-3 after MintToken, got out=%v err=%v", out6, err)
	}

	// 6. Bounded 1x 401 recovery across Call (preserving Idempotency-Key), Catalog, Executions.Get/Rerun, and StreamEvents.
	stateMu.Lock()
	clear(validTokens)
	stateMu.Unlock()
	out401, err := Call[struct{}, map[string]string](ctx, client, "acme:ping", struct{}{}, WithIdempotencyKey("idem-keep-401"))
	if err != nil || out401.Output["idem"] != "idem-keep-401" || out401.Output["auth"] != "Bearer eyJ.go-tok-5.sig" {
		t.Fatalf("401 recovery on Call failed: out=%v err=%v", out401, err)
	}

	stateMu.Lock()
	clear(validTokens)
	stateMu.Unlock()
	if _, err := client.Catalog(ctx); err != nil {
		t.Fatalf("401 recovery on Catalog failed: %v", err)
	}

	stateMu.Lock()
	clear(validTokens)
	stateMu.Unlock()
	if rec, err := client.Executions().Get(ctx, "exec_1"); err != nil || rec.ExecutionID != "exec_1" {
		t.Fatalf("401 recovery on Executions.Get failed: rec=%+v err=%v", rec, err)
	}

	stateMu.Lock()
	clear(validTokens)
	stateMu.Unlock()
	if rec, err := client.Executions().Rerun(ctx, "exec_1"); err != nil || rec.Attempt == nil || *rec.Attempt != 2 {
		t.Fatalf("401 recovery on Executions.Rerun failed: rec=%+v err=%v", rec, err)
	}

	stateMu.Lock()
	clear(validTokens)
	stateMu.Unlock()
	stream, err := client.StreamEvents(ctx, WithStreamEvents("acme:invoice.paid"), WithLastEventID("ev_0"))
	if err != nil {
		t.Fatalf("401 recovery on StreamEvents failed: %v", err)
	}
	ev, err := stream.Next(ctx)
	if err != nil || ev.ID != "ev_1" || ev.Event != "invoice.paid" || ev.Data != `{"ok":true}` {
		t.Fatalf("unexpected StreamEvent: %+v err=%v", ev, err)
	}
	if _, err := stream.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after SSE stream close, got %v", err)
	}
	_ = stream.Close()

	// 7. Persistent 401 stops strictly after 1 retry (2 HTTP attempts total).
	stateMu.Lock()
	force401 = true
	attemptsBefore := runtimeAttempts
	exchangesBefore := exchangeCount
	stateMu.Unlock()
	_, err = Call[struct{}, map[string]string](ctx, client, "acme:ping", struct{}{})
	assertRuntimeError(t, err, "invalid_execution_token", 401, false, "")
	stateMu.Lock()
	gotAttempts := runtimeAttempts - attemptsBefore
	gotExchanges := exchangeCount - exchangesBefore
	stateMu.Unlock()
	if gotAttempts != 2 || gotExchanges != 1 {
		t.Fatalf("persistent 401 attempts=%d exchanges=%d, want 2 and 1", gotAttempts, gotExchanges)
	}

	// 8. Static token client NEVER retries on 401 and rejects MintToken with AUTH_MINT_UNSUPPORTED.
	staticClient, err := New(Config{EngineURL: srv.URL, Token: "fused-tok-static-go"})
	if err != nil {
		t.Fatalf("New staticClient failed: %v", err)
	}
	stateMu.Lock()
	staticBefore := runtimeAttempts
	stateMu.Unlock()
	_, err = Call[struct{}, map[string]string](ctx, staticClient, "acme:ping", struct{}{})
	assertRuntimeError(t, err, "invalid_execution_token", 401, false, "")
	stateMu.Lock()
	staticDelta := runtimeAttempts - staticBefore
	stateMu.Unlock()
	if staticDelta != 1 {
		t.Fatalf("static token 401 made %d HTTP attempts, want strictly 1", staticDelta)
	}
	_, err = staticClient.MintToken(ctx, MintTokenRequest{Allow: []string{"acme:ping"}})
	assertRuntimeError(t, err, CodeAuthMintUnsupported, 400, false, "")
}

// TestBuiltinAdaptersAndCLIDevAuth verifies all 6 built-in assertion adapters, security guards, and no double-exchange.
func TestBuiltinAdaptersAndCLIDevAuth(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// 1. K8sServiceAccount reads rotated files fresh and enforces ASCII <= 8192 bytes.
	k8sPath := filepath.Join(dir, "k8s-token")
	if err := os.WriteFile(k8sPath, []byte("eyJ.k8s-v1.sig\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k8s := K8sServiceAccount(k8sPath)
	if got, err := k8s.Assertion(ctx, "https://engine.example"); err != nil || got != "eyJ.k8s-v1.sig" {
		t.Fatalf("k8s v1 failed: got=%q err=%v", got, err)
	}
	if err := os.WriteFile(k8sPath, []byte("eyJ.k8s-v2.sig\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := k8s.Assertion(ctx, "https://engine.example"); err != nil || got != "eyJ.k8s-v2.sig" {
		t.Fatalf("k8s v2 failed: got=%q err=%v", got, err)
	}
	if err := os.WriteFile(k8sPath, []byte(strings.Repeat("a", 8193)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := k8s.Assertion(ctx, "https://engine.example"); err == nil {
		t.Fatal("expected K8sServiceAccount to reject >8192 byte token")
	}

	// 2. AWSWebIdentity reads AWS_WEB_IDENTITY_TOKEN_FILE fresh on rotation.
	awsPath := filepath.Join(dir, "aws-token")
	if err := os.WriteFile(awsPath, []byte("eyJ.aws-v1.sig\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(awsWebIdentityFileEnvVar, awsPath)
	aws := AWSWebIdentity()
	if got, err := aws.Assertion(ctx, "https://engine.example"); err != nil || got != "eyJ.aws-v1.sig" {
		t.Fatalf("aws v1 failed: got=%q err=%v", got, err)
	}
	if err := os.WriteFile(awsPath, []byte("eyJ.aws-v2.sig"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := aws.Assertion(ctx, "https://engine.example"); err != nil || got != "eyJ.aws-v2.sig" {
		t.Fatalf("aws v2 failed: got=%q err=%v", got, err)
	}

	// 3. GitHubActions enforces HTTPS, preserves query params, sends bearer header, blocks redirects, and caps 32 KiB.
	var ghURL, ghAuth string
	t.Setenv(actionsTokenURLVar, "https://token.actions.githubusercontent.com/id?api-version=2.0")
	t.Setenv(actionsTokenSecretVar, "gh-secret-req")
	ghClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			ghURL = req.URL.String()
			ghAuth = req.Header.Get("Authorization")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"value":"eyJ.gh-jwt.sig"}`)),
			}, nil
		}),
	}
	gh := GitHubActions(WithGitHubHTTPClient(ghClient))
	if got, err := gh.Assertion(ctx, "https://engine.example"); err != nil || got != "eyJ.gh-jwt.sig" {
		t.Fatalf("GitHubActions failed: got=%q err=%v", got, err)
	}
	if ghURL != "https://token.actions.githubusercontent.com/id?api-version=2.0&audience=https%3A%2F%2Fengine.example" || ghAuth != "Bearer gh-secret-req" {
		t.Fatalf("unexpected GitHubActions request: url=%q auth=%q", ghURL, ghAuth)
	}

	// Reject oversized (>32 KiB) GitHubActions response.
	ghHuge := GitHubActions(WithGitHubHTTPClient(&http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", 33*1024))),
			}, nil
		}),
	}))
	if _, err := ghHuge.Assertion(ctx, "https://engine.example"); err == nil {
		t.Fatal("expected GitHubActions to reject >32 KiB response")
	}

	// Reject plaintext HTTP GitHubActions URL.
	t.Setenv(actionsTokenURLVar, "http://token.actions.githubusercontent.com/id")
	if _, err := GitHubActions().Assertion(ctx, "https://engine.example"); err == nil {
		t.Fatal("expected GitHubActions to reject non-HTTPS URL")
	}

	// 4. GCPMetadata requests hardcoded 169.254.169.254 with Metadata-Flavor: Google and bypasses ambient HTTP_PROXY.
	var gcpURL, gcpFlavor string
	gcp := GCPMetadata(WithGCPHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gcpURL = req.URL.String()
			gcpFlavor = req.Header.Get("Metadata-Flavor")
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("eyJ.gcp-jwt.sig\n")),
			}, nil
		}),
	}))
	if got, err := gcp.Assertion(ctx, "https://engine.example"); err != nil || got != "eyJ.gcp-jwt.sig" {
		t.Fatalf("GCPMetadata failed: got=%q err=%v", got, err)
	}
	wantGCP := "http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/identity?audience=https%3A%2F%2Fengine.example&format=full"
	if gcpURL != wantGCP || gcpFlavor != "Google" {
		t.Fatalf("unexpected GCPMetadata request: url=%q flavor=%q", gcpURL, gcpFlavor)
	}
	// Confirm default GCPMetadata() transport sets Proxy: nil so ambient HTTP_PROXY never captures link-local IMDS requests.
	defaultGCP := GCPMetadata().(*gcpMetadataAdapter)
	gcpTransport, ok := defaultGCP.httpClient.Transport.(*http.Transport)
	if !ok || gcpTransport == nil || gcpTransport.Proxy != nil {
		t.Fatalf("expected default GCPMetadata transport with Proxy == nil, got %#v", defaultGCP.httpClient.Transport)
	}

	// 5. Custom propagates cancellation and clears m.inFlight atomically so the next caller starts a fresh exchange.
	canceledCh := make(chan struct{})
	var attemptCount atomic.Int32
	cancelCtx, cancel := context.WithCancel(ctx)
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Serve exchange and execute so the immediately following caller proves a fresh refresh ran.
		if r.URL.Path == "/v1/tokens/exchange" {
			writeJSON(w, http.StatusOK, makeTestExchangeResponse("eyJ.post-cancel-go.sig", 300, nil))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"executionId": "exec_post_cancel",
			"status":      "succeeded",
			"output":      map[string]bool{"recovered": true},
		})
	}))
	t.Cleanup(slowSrv.Close)
	cancelClient, err := New(Config{
		EngineURL: slowSrv.URL,
		Auth: OIDC(OIDCConfig{
			Grant: "checkout-backend",
			Assertion: Custom(func(c context.Context, _ string) (string, error) {
				// Hold attempt #1 open until cancelled, then linger briefly to detect any stale inFlight attachment.
				if attemptCount.Add(1) == 1 {
					<-c.Done()
					close(canceledCh)
					time.Sleep(40 * time.Millisecond)
					return "", c.Err()
				}
				return "eyJ.fresh-after-cancel.sig", nil
			}),
		}),
	})
	if err != nil {
		t.Fatalf("New cancelClient failed: %v", err)
	}
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	_, err = Call[struct{}, any](cancelCtx, cancelClient, "acme:ping", struct{}{})
	assertRuntimeError(t, err, CodeCancelled, 0, false, "")
	// Immediately start a fresh call while attempt #1 is still winding down — must start attempt #2 and succeed.
	recoveredOut, err := Call[struct{}, map[string]bool](ctx, cancelClient, "acme:ping", struct{}{})
	if err != nil || !recoveredOut.Output["recovered"] {
		t.Fatalf("fresh call after singleflight cancel failed: out=%v err=%v", recoveredOut, err)
	}
	if got := attemptCount.Load(); got != 2 {
		t.Fatalf("assertion attempt count = %d, want 2", got)
	}
	select {
	case <-canceledCh:
	case <-time.After(time.Second):
		t.Fatal("expected Custom assertion context to cancel when sole caller cancelled")
	}

	// 6. CLIDevAuth invokes fused-cli without shell, omits unsupported flags, handles oversized stdout fast, and avoids double-exchange.
	argvPath := filepath.Join(dir, "argv.txt")
	stubPath := filepath.Join(dir, "fused-cli")
	script := fmt.Sprintf(
		"#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nprintf '{\"access_token\":\"eyJ.go-cli-dev.sig\",\"expires_in\":300,\"token_type\":\"Bearer\"}'\n",
		argvPath,
	)
	if err := os.WriteFile(stubPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Verify oversized CLI stdout (> pipe buffer size) fails fast with CodeResponseTooLarge instead of hanging until 10s timeout.
	hugeStubPath := filepath.Join(dir, "fused-cli-huge")
	hugeScript := "#!/bin/sh\nhead -c 262144 /dev/zero | tr '\\0' 'x'\n"
	if err := os.WriteFile(hugeStubPath, []byte(hugeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	startHuge := time.Now()
	_, hugeErr := invokeCLIDevMint(ctx, "checkout-dev", hugeStubPath, "http://127.0.0.1:28081")
	assertRuntimeError(t, hugeErr, CodeResponseTooLarge, 0, false, "")
	if elapsed := time.Since(startHuge); elapsed > 2*time.Second {
		t.Fatalf("oversized CLI stdout took %s (possible pipe deadlock before Wait)", elapsed)
	}

	var exchangeHits atomic.Int32
	cliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tokens/exchange" {
			exchangeHits.Add(1)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": "should_not_exchange"}})
			return
		}
		if r.URL.Path == "/v1/execute" {
			if r.Header.Get("Authorization") != "Bearer eyJ.go-cli-dev.sig" {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": "unauthorized"}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"executionId": "exec_cli", "status": "succeeded", "output": map[string]bool{"cli": true}})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/events/stream") {
			if r.Header.Get("Authorization") != "Bearer eyJ.go-cli-dev.sig" {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": "unauthorized"}})
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: ping\ndata: {\"ok\":true}\n\n")
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "not_found"}})
	}))
	t.Cleanup(cliSrv.Close)

	directCLI, err := New(Config{
		EngineURL: cliSrv.URL,
		Auth:      CLIDevAuth(CLIDevAuthConfig{Grant: "checkout-dev", BinaryPath: stubPath}),
	})
	if err != nil {
		t.Fatalf("New directCLI failed: %v", err)
	}
	if out, err := Call[struct{}, map[string]bool](ctx, directCLI, "acme:ping", struct{}{}); err != nil || !out.Output["cli"] {
		t.Fatalf("directCLI Call failed: out=%v err=%v", out, err)
	}

	wrappedCLI, err := New(Config{
		EngineURL: cliSrv.URL,
		Auth: OIDC(OIDCConfig{
			Grant:     "checkout-dev",
			Assertion: CLIDevAuth(CLIDevAuthConfig{}),
		}),
	})
	if err != nil {
		t.Fatalf("New wrappedCLI failed: %v", err)
	}
	if out, err := Call[struct{}, map[string]bool](ctx, wrappedCLI, "acme:ping", struct{}{}); err != nil || !out.Output["cli"] {
		t.Fatalf("wrappedCLI Call failed: out=%v err=%v", out, err)
	}

	// Verify exact non-shell argv written by the fake fused-cli script (`grant mint <grant> --json`).
	argvRaw, err := os.ReadFile(argvPath)
	if err != nil {
		t.Fatal(err)
	}
	gotArgv := strings.Split(strings.TrimSpace(string(argvRaw)), "\n")
	wantArgv := []string{"grant", "mint", "checkout-dev", "--json"}
	if strings.Join(gotArgv, "|") != strings.Join(wantArgv, "|") {
		t.Fatalf("CLIDevAuth argv = %q, want %q", gotArgv, wantArgv)
	}

	// Verify WithStreamAuth overrides dynamic auth on StreamEvents cleanly without /v1/tokens/exchange.
	staticClient, err := New(Config{EngineURL: cliSrv.URL, Token: "fused-unrelated"})
	if err != nil {
		t.Fatalf("New staticClient failed: %v", err)
	}
	stream, err := staticClient.StreamEvents(ctx, WithStreamAuth(CLIDevAuth(CLIDevAuthConfig{Grant: "checkout-dev"})))
	if err != nil {
		t.Fatalf("StreamEvents with WithStreamAuth failed: %v", err)
	}
	ev, err := stream.Next(ctx)
	if err != nil || ev.Event != "ping" || ev.Data != `{"ok":true}` {
		t.Fatalf("unexpected WithStreamAuth event: %+v err=%v", ev, err)
	}
	_ = stream.Close()

	if hits := exchangeHits.Load(); hits != 0 {
		t.Fatalf("expected 0 /v1/tokens/exchange hits for CLIDevAuth, got %d", hits)
	}
}
