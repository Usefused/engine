package engine

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/shared/models"
	"go.opentelemetry.io/otel/trace"
)

// TestPrepareProviderRequest_DefaultHeaders verifies valid default headers are
// injected without overriding caller-supplied headers, and protected or CRLF
// headers fail closed before reaching req.Header.
func TestPrepareProviderRequest_DefaultHeaders(t *testing.T) {
	span := trace.SpanFromContext(context.Background())

	t.Run("injects valid headers and preserves caller headers", func(t *testing.T) {
		srv := &models.Service{
			BaseURL: "https://api.example.test",
			DefaultHeaders: models.DefaultHeaders{
				"X-Tenant":     "tenant-a",
				"X-Override":   "default-value",
				"X-Client-App": "fused-test",
			},
		}
		obj := &models.IntegrationObject{
			Path:   "/items",
			Method: http.MethodGet,
			Parameters: models.Parameters{
				{Name: "X-Override", In: "header"},
			},
		}
		req, err := prepareProviderRequest(context.Background(), srv, obj, map[string]any{"X-Override": "caller-value"}, nil, nil, nil, span)
		if err != nil {
			t.Fatalf("prepareProviderRequest failed: %v", err)
		}
		if req.Header.Get("X-Tenant") != "tenant-a" || req.Header.Get("X-Client-App") != "fused-test" {
			t.Fatalf("expected default headers to be injected, got %#v", req.Header)
		}
		if req.Header.Get("X-Override") != "caller-value" {
			t.Fatalf("expected caller header to win over default, got %q", req.Header.Get("X-Override"))
		}
	})

	rejectCases := []struct {
		name    string
		headers models.DefaultHeaders
		params  map[string]any
		obj     *models.IntegrationObject
		wantErr string
	}{
		{
			name:    "rejects protected Authorization header",
			headers: models.DefaultHeaders{"Authorization": "Bearer sneaky"},
			wantErr: "protected header",
		},
		{
			name:    "rejects protected Host header case-insensitively",
			headers: models.DefaultHeaders{"hOsT": "evil.example"},
			wantErr: "protected header",
		},
		{
			name:    "rejects protected Cookie header",
			headers: models.DefaultHeaders{"Cookie": "session=hijack"},
			wantErr: "protected header",
		},
		{
			name:    "rejects CRLF in value",
			headers: models.DefaultHeaders{"X-Custom": "safe\r\nX-Injected: evil"},
			wantErr: "header value is invalid",
		},
		{
			name:    "rejects invalid header name",
			headers: models.DefaultHeaders{"Bad Header": "value"},
			wantErr: "header name is invalid",
		},
		{
			name:    "rejects CRLF default header even when caller supplied same header",
			headers: models.DefaultHeaders{"X-Override": "bad\r\nvalue"},
			params:  map[string]any{"X-Override": "caller-value"},
			obj: &models.IntegrationObject{
				Path:   "/items",
				Method: http.MethodGet,
				Parameters: models.Parameters{
					{Name: "X-Override", In: "header"},
				},
			},
			wantErr: "header value is invalid",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			obj := tc.obj
			// Default to a simple GET endpoint when the case does not declare header parameters.
			if obj == nil {
				obj = &models.IntegrationObject{Path: "/items", Method: http.MethodGet}
			}
			srv := &models.Service{
				BaseURL:        "https://api.example.test",
				DefaultHeaders: tc.headers,
			}
			req, err := prepareProviderRequest(context.Background(), srv, obj, tc.params, nil, nil, nil, span)
			if err == nil {
				t.Fatalf("expected error containing %q, got request %v", tc.wantErr, req)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}
