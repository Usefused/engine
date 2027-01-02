# Fused Go Runtime (`github.com/Usefused/fused-go`)

`github.com/Usefused/fused-go` is the zero-dependency, goroutine-safe static HTTP runtime SDK for Fused Engine on **Go 1.24+**. Built purely on the Go standard library (`net/http`, `encoding/json`, `context`, `sync`), it targets Engine's single `/v1/*` runtime surface with generic type-safe calls, zero-secret OIDC auto-minting, depth-1 delegation, and SSE webhook streaming.

## Installation

```sh
go get github.com/Usefused/fused-go
```

## Zero-Secret OIDC Authentication (Recommended)

Configure `fused.Config{EngineURL, Auth: fused.OIDC(...)}` so Go services hold **zero static Fused secrets**. The client acquires short-lived workload OIDC assertions, exchanges them via `POST /v1/tokens/exchange` for short-lived revocable opaque runtime tokens (`fused-tok-...`), refreshes proactively in the background (`refreshLead = min(60s, floor(ttl * 0.20))`, `hardFloor = min(10s, floor(ttl * 0.05))`), coalesces concurrent goroutines via singleflight, and performs at most one bounded `401` recovery retry.

```go
package main

import (
	"context"
	"fmt"
	"os"

	fused "github.com/Usefused/fused-go"
)

type GetInvoiceInput struct {
	InvoiceID string `json:"invoiceId"`
}

type Invoice struct {
	ID          string `json:"id"`
	AmountCents int    `json:"amountCents"`
	Status      string `json:"status"`
}

func main() {
	ctx := context.Background()

	// Auto-detects workload identity:
	// K8s SA -> GitHub Actions -> GCP metadata -> AWS web identity -> local CLI dev auth
	client, err := fused.New(fused.Config{
		EngineURL: os.Getenv("FUSED_ENGINE_URL"),
		Auth: fused.OIDC(fused.OIDCConfig{
			Grant: "checkout-backend",
		}),
	})
	if err != nil {
		panic(err)
	}

	receipt, err := fused.Call[GetInvoiceInput, Invoice](
		ctx,
		client,
		"acme-billing:getInvoice",
		GetInvoiceInput{InvoiceID: "inv_123"},
		fused.WithSelector(fused.Selector{
			EndUserRef: "cust_42",
			AuthName:   "acme_oauth",
			ReturnURL:  "https://app.example/oauth/done",
		}),
		fused.WithPagination(fused.Pagination{MaxPages: 3}),
		fused.WithWaitSeconds(10),
	)
	if err != nil {
		panic(err)
	}
	switch receipt.Status {
	case fused.StatusCompleted, fused.StatusSucceeded:
		fmt.Printf("invoice %s: %s\n", receipt.Output.ID, receipt.Output.Status)
	case fused.StatusActionRequired:
		fmt.Printf("connect user at: %s\n", receipt.ActionRequired.AuthorizeURL)
	default:
		fmt.Printf("status=%s err=%+v\n", receipt.Status, receipt.Error)
	}
}
```

### Built-in Assertion Adapters

Set `OIDCConfig.Assertion` explicitly (or pass `fused.CLIDevAuth(...)` directly as `Config.Auth` in local development):

| Adapter | Source & Security Guardrails |
| --- | --- |
| `fused.K8sServiceAccount(paths...)` | Re-reads projected ServiceAccount JWT file fresh on each refresh (checks `/var/run/secrets/tokens/fused-oidc` first, then `/var/run/secrets/kubernetes.io/serviceaccount/token`). |
| `fused.GitHubActions(opts...)` | Calls `ACTIONS_ID_TOKEN_REQUEST_URL` with `ACTIONS_ID_TOKEN_REQUEST_TOKEN` and `?audience=<engineURL>`. Supports `WithGitHubAudience` and `WithGitHubHTTPClient`; enforces HTTPS, no redirects, 32 KiB cap, and 10s timeout. |
| `fused.GCPMetadata(opts...)` | Queries hardcoded `http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/identity` with `Metadata-Flavor: Google`, bypassing proxies and blocking redirects. Supports `WithGCPAudience` and `WithGCPHTTPClient`. |
| `fused.AWSWebIdentity(tokenFiles...)` | Re-reads `AWS_WEB_IDENTITY_TOKEN_FILE` (or explicit path) fresh on each refresh for EKS Pod Identity / IRSA with zero AWS SDK dependencies. |
| `fused.CLIDevAuth(fused.CLIDevAuthConfig{Grant, BinaryPath})` | Local-dev-only provider executing `fused-cli grant mint <grant> --json` directly via `os/exec` (no shell). Disabled for non-loopback origins unless `FUSED_ALLOW_CLI_DEV_AUTH=1` is set. Cannot be combined with `Narrow` or `ActorToken`. |
| `fused.Custom(func(ctx, audience) (string, error))` | Arbitrary workload OIDC assertion callback (SPIRE, Vault OIDC, Okta, tests) with context propagation and wire token validation. |

```go
// Explicit Kubernetes projected SA + dynamic end-user actor JWT + narrowing
expiresIn := 300
rpm := 20
agentClient, err := fused.New(fused.Config{
	EngineURL: "https://engine.acme.internal",
	Auth: fused.OIDC(fused.OIDCConfig{
		Grant:     "support-triage-agent",
		Assertion: fused.K8sServiceAccount("/var/run/secrets/tokens/fused-oidc"),
		ActorTokenFunc: func(ctx context.Context) (string, error) {
			return currentUserIDToken(ctx)
		},
		Narrow: &fused.NarrowConfig{
			Allow:        []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
			Transports:   []fused.RuntimeTransport{fused.TransportRuntime},
			ExpiresIn:    &expiresIn,
			RateLimitRPM: &rpm,
		},
	}),
})
```

> **Break-glass static tokens:** `fused.Config{EngineURL, Token}` remains supported when an Execution Grant explicitly enables `allow_static_tokens`. Specifying both `Token` and `Auth` returns an error.

## Minting, Delegation, Receipts & Event Streaming

### One-off narrowed token minting (`client.MintToken`)

Mint a narrowed short-lived token (for example for an `/mcp` agent session) without mutating the client's cached token:

```go
ttl := 300
mcpCred, err := client.MintToken(ctx, fused.MintTokenRequest{
	Allow:      []string{"acme-billing:getInvoice"},
	Transports: []fused.RuntimeTransport{fused.TransportMCP},
	ActorToken: userIDToken,
	ExpiresIn:  &ttl,
})
```

### Depth-1 substitute token delegation (`client.Tokens().CreateSubstitute`)

```go
subTTL := 900
subRPM := 20
subConc := 4
sub, err := client.Tokens().CreateSubstitute(ctx, fused.CreateSubstituteTokenRequest{
	Name:             "triage-agent-session-4821",
	Allow:            []string{"acme-billing:getInvoice", "billing-ops:refundInvoice"},
	VersionPins:      map[string]string{"acme-billing": "1.0.0"},
	Events:           []string{},
	Transports:       []fused.RuntimeTransport{fused.TransportMCP},
	Bindings:         []fused.SubstituteTokenBinding{{Service: "acme-billing", AuthName: "acme_oauth", EndUserRef: "cust_42"}},
	ExpiresIn:        &subTTL,
	RateLimitRPM:     &subRPM,
	ConcurrencyLimit: &subConc,
})
```

### Durable receipts, dynamic calls, OAuth connect & catalog discovery

```go
// Async execution returning the full typed ExecutionReceipt
receipt, err := fused.Call[RefundInput, RefundReceipt](
	ctx,
	client,
	"billing-ops:refundInvoice",
	RefundInput{InvoiceID: "inv_123", Reason: "duplicate_charge"},
	fused.WithAsync(),
	fused.WithWaitSeconds(0),
)

// Poll or rerun using the caller-held read handle
latest, err := fused.GetExecution[RefundReceipt](ctx, client, receipt.ExecutionID, fused.WithReadHandle(receipt.ReadHandle))
rerun, err := fused.RerunExecution[RefundReceipt](ctx, client, receipt.ExecutionID, fused.WithReadHandle(receipt.ReadHandle))

// Optional explicit end-user OAuth status check and connect session start
connStatus, err := client.Connect().Status(ctx, fused.ConnectStatusRequest{Service: "github", EndUserRef: "user_42"})
if err == nil && !connStatus.Connected {
	started, _ := client.Connect().Start(ctx, fused.ConnectStartRequest{
		Service:    "github",
		EndUserRef: "user_42",
		ReturnURL:  "https://app.example/integrations",
	})
	fmt.Println(started.AuthorizeURL)
}

// Dynamic raw JSON receipt call and token-filtered catalog discovery
rawReceipt, err := client.CallRaw(ctx, "acme-billing:getInvoice", map[string]any{"invoiceId": "inv_123"})
catalog, err := client.Catalog(ctx)
```

### Inbound webhook event streaming (`client.StreamEvents`)

Subscribe to verified provider webhook deliveries over Server-Sent Events (`GET /v1/events/stream`):

```go
stream, err := client.StreamEvents(
	ctx,
	fused.WithStreamEvents("github:push", "acme-billing:invoice.paid"),
	fused.WithLastEventID(savedCursor),
)
if err != nil {
	return err
}
defer stream.Close()

for {
	ev, err := stream.Next(ctx)
	if errors.Is(err, io.EOF) {
		break
	}
	if err != nil {
		return err
	}
	fmt.Printf("event=%s id=%s data=%s\n", ev.Event, ev.ID, ev.Data)
}
```

## Static Type Generation (`fused-cli grant sync`)

Generate typed Go request/response structs and operation helpers scoped to an Execution Grant:

```sh
# Emits fused/generated/fused_catalog_gen.go (default package: fusedcatalog)
fused-cli grant sync checkout-backend --language go --go-package fusedcatalog

# Verify no catalog drift in CI without writing files
fused-cli grant sync checkout-backend --language go --check
```

## Security & Runtime Invariants

- **TLS required:** `fused.ValidateEngineOrigin` enforces `https://` except for explicit loopback IP literals (`127.x.x.x` and `::1`), rejecting embedded credentials, queries, fragments, and non-root paths.
- **No redirects & no silent POST retries:** `HTTPClient` is cloned without mutating caller transports, `CheckRedirect` unconditionally returns `fused.ErrRedirectRejected`, and POST bodies are wrapped in a one-shot reader so `net/http` never auto-retries ambiguous writes.
- **Secret redaction & sanitized errors:** `Client`, `Config`, `OIDCConfig`, `MintTokenRequest`, `MintedToken`, `CreateSubstituteTokenResponse`, and `ExecutionReceipt` redact bearer tokens, actor tokens, and `ReadHandle` in `String()` / `GoString()`. `*fused.RuntimeError` exposes only bounded `Code`, `Status`, `Retryable`, and safe `ExecutionID`.

## Local Testing

Run the race-checked test suite from `engine-release/runtime/sdk-go`:

```sh
go test -race ./...
```
