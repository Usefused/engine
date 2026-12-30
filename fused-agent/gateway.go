// Package fusedagent isolates per-runtime AI gateway credentials and outbound HTTP transport policy.
package fusedagent

import (
	"net"
	"net/http"
	"time"
)

const gatewayHTTPTimeout = 180 * time.Second

// gatewayTransport attaches isolated model credentials per runtime without reading ambient proxies or env vars.
type gatewayTransport struct {
	base     http.RoundTripper
	apiKey   string
	registry bool
}

// newGatewayHTTPClient constructs a dedicated HTTP client that blocks redirects and ambient proxy overrides.
func newGatewayHTTPClient(apiKey string, registry bool) *http.Client {
	transport := &http.Transport{
		// Never inherit HTTP_PROXY/HTTPS_PROXY so credentials cannot be diverted to an ambient proxy.
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Timeout: gatewayHTTPTimeout,
		Transport: &gatewayTransport{
			base:     transport,
			apiKey:   apiKey,
			registry: registry,
		},
		// Refuse redirects so gateway credentials are never replayed to a different host.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// RoundTrip clones the request and applies Bearer plus optional Registry X-API-Key authentication.
func (t *gatewayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.apiKey)
	// Registry routes authenticate licensed gateways via X-API-Key; custom providers must never receive it.
	if t.registry {
		clone.Header.Set("X-API-Key", t.apiKey)
	} else {
		clone.Header.Del("X-API-Key")
	}
	return t.base.RoundTrip(clone)
}
