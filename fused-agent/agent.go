// Package fusedagent builds and starts Fused's in-process embedded Harnest workspace assistant.
package fusedagent

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/usefused/harnest/sdk/go/harnest"
	"harnest.dev/harnest/embedded"
)

const (
	agentName              = "fused_agent"
	embeddedName           = "fused-agent"
	defaultMaxConcurrency  = 8
	defaultMaxBodyBytes    = int64(1 << 20)
	defaultRequestTimeout  = 300 * time.Second
)

// Config supplies Engine-resolved gateway and actor identity settings for one embedded runtime.
type Config struct {
	GatewayURL      string
	GatewayKey      string
	Model           string
	IdentityKey     string
	RegistryGateway bool
}

// Start validates cfg and starts an isolated in-process Harnest runtime for the Fused workspace agent.
func Start(ctx context.Context, cfg Config) (*embedded.Runtime, error) {
	gatewayURL := strings.TrimSpace(cfg.GatewayURL)
	gatewayKey := strings.TrimSpace(cfg.GatewayKey)
	modelName := strings.TrimSpace(cfg.Model)
	identityKey := strings.TrimSpace(cfg.IdentityKey)
	// Missing gateway or identity settings must fail closed before accepting authenticated requests.
	if gatewayURL == "" || gatewayKey == "" || modelName == "" || identityKey == "" {
		return nil, errors.New("Fused agent gateway URL, credential, model, and identity key are required")
	}
	skillSource, err := newEmbeddedSkillSource()
	// Abort startup when embedded skill playbooks fail validation.
	if err != nil {
		return nil, err
	}

	reg := harnest.NewRegistry()
	reg.OnAuthenticate(func(_ context.Context, req harnest.AuthRequest) (*harnest.AuthPrincipal, error) {
		identity, err := VerifyFusedBearer(req.Header("authorization"), identityKey, time.Now())
		// Reject missing, forged, or expired Engine identities before Harnest touches sessions or continuations.
		if err != nil {
			return nil, err
		}
		return &harnest.AuthPrincipal{
			UserID: identity.UserID,
			Claims: identity.Claims,
		}, nil
	})
	reg.RegisterSkillSource("fused", skillSource)
	reg.Lifecycle().ModelLifecycle("default", harnest.ModelLifecycleHooks{
		// Serialize browser tool calls across frontend suspension boundaries.
		Before: func(_ *harnest.Ctx, body map[string]any) (map[string]any, error) {
			body["parallel_tool_calls"] = false
			return body, nil
		},
	})

	model := harnest.NewModel(harnest.ModelConfig{
		ID:               "default",
		Provider:         "openai_compatible",
		Model:            modelName,
		BaseURL:          gatewayURL,
		APIStyle:         harnest.APIStyleChatCompletions,
		MaxAttempts:      1,
		AllowEmptyAPIKey: true,
	})
	agent := harnest.NewAgent(harnest.AgentConfig{
		Name:        agentName,
		History:     harnest.HistorySession,
		Model:       model,
		Instruction: strings.TrimSpace(instructionsMarkdown),
		Description: "Helps teams inspect Fused workspace data and edit drafts using authenticated, permission-aware tools.",
		Tools:       ClientTools(),
	})

	return embedded.Start(ctx, agent, embedded.Options{
		Registry:       reg,
		Name:           embeddedName,
		MaxConcurrency: defaultMaxConcurrency,
		MaxBodyBytes:   defaultMaxBodyBytes,
		RequestTimeout: defaultRequestTimeout,
		HTTPClient:     newGatewayHTTPClient(gatewayKey, cfg.RegistryGateway),
	})
}
