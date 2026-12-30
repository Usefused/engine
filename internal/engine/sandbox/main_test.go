package sandbox

import (
	"encoding/json"
	"net/url"
	"reflect"
	"testing"

	"github.com/Usefused/engine/internal/shared/config"
)

func init() {
	cfg = &config.Config{
		Sandbox: config.SandboxConfig{
			SessionMaxAgeSeconds:   300,
			ToolCallTimeoutSeconds: 1,
		},
	}
}

// TestQueryOrFormToJSON verifies webhook query/form parameters convert deterministically to JSON objects.
func TestQueryOrFormToJSON(t *testing.T) {
	tests := []struct {
		name    string
		values  url.Values
		wantMap map[string]any
	}{
		{
			name: "Single values",
			values: url.Values{
				"event":  []string{"user.created"},
				"userId": []string{"123"},
			},
			wantMap: map[string]any{
				"event":  "user.created",
				"userId": "123",
			},
		},
		{
			name: "Duplicate keys (arrays)",
			values: url.Values{
				"tag": []string{"admin", "user"},
				"id":  []string{"1"},
			},
			wantMap: map[string]any{
				"tag": []any{"admin", "user"},
				"id":  "1",
			},
		},
		{
			name:    "Empty values",
			values:  url.Values{},
			wantMap: map[string]any{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotBytes, err := queryOrFormToJSON(tt.values)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var gotMap map[string]any
			if err := json.Unmarshal(gotBytes, &gotMap); err != nil {
				t.Fatalf("failed to unmarshal got: %v", err)
			}

			if !reflect.DeepEqual(gotMap, tt.wantMap) {
				t.Errorf("queryOrFormToJSON() = %v, want %v", gotMap, tt.wantMap)
			}
		})
	}
}
