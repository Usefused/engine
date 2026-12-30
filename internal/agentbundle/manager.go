// Package agentbundle manages the lifecycle of the in-process embedded Fused workspace agent.
package agentbundle

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	fusedagent "github.com/Usefused/engine/fused-agent"
	"harnest.dev/harnest/embedded"
)

const inProcessEndpoint = "http://inproc"

// Status describes the current readiness snapshot of the embedded Fused agent runtime.
type Status struct {
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

// Options configures the embedded Fused agent gateway and actor identity boundary.
type Options struct {
	ConfigPath      string
	EngineURL       string
	Version         string
	CacheDir        string
	ArchivePath     string
	GatewayURL      string
	GatewayKey      string
	Model           string
	IdentityKey     string
	RegistryGateway string
}

// Manager owns one isolated in-process embedded Harnest runtime. Constructing it never starts inference or listeners.
type Manager struct {
	options   Options
	mu        sync.RWMutex
	status    Status
	endpoint  string
	transport http.RoundTripper
	handler   http.Handler
	runtime   *embedded.Runtime
	cancel    context.CancelFunc
	done      chan struct{}
	startOnce sync.Once
}

// New validates baseline options without starting the embedded runtime.
func New(options Options) (*Manager, error) {
	// Reject an empty Engine URL so callers keep the historical configuration invariant.
	if options.EngineURL == "" {
		return nil, errors.New("local agent requires an Engine URL")
	}
	return &Manager{
		options: options,
		status:  Status{State: "starting", Message: "Starting Fused Agent"},
		done:    make(chan struct{}),
	}, nil
}

// Status returns a consistent readiness snapshot without blocking Engine request handling.
func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

// Endpoint exposes the in-memory endpoint and round-tripper only while the embedded runtime is ready.
func (m *Manager) Endpoint() (string, http.RoundTripper) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	// Only a healthy runtime may remain available to authenticated callers.
	if m.status.State != "ready" {
		return "", nil
	}
	return m.endpoint, m.transport
}

// Handler returns the embedded HTTP/SSE handler while ready, or nil when unavailable.
func (m *Manager) Handler() http.Handler {
	m.mu.RLock()
	defer m.mu.RUnlock()
	// Only a healthy runtime may handle authenticated requests.
	if m.status.State != "ready" {
		return nil
	}
	return m.handler
}

// set revokes live endpoints whenever the embedded runtime leaves its ready state.
func (m *Manager) set(state, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status = Status{State: state, Message: message}
	// Clear transport and handler pointers so stopped runtimes can never receive requests.
	if state != "ready" {
		m.endpoint = ""
		m.transport = nil
		m.handler = nil
	}
}

// Start initializes the embedded Harnest runtime in the background, independently of Engine readiness.
func (m *Manager) Start(parent context.Context) {
	m.startOnce.Do(func() {
		ctx, cancel := context.WithCancel(parent)
		m.mu.Lock()
		m.cancel = cancel
		m.mu.Unlock()
		go func() {
			defer close(m.done)
			m.run(ctx)
		}()
	})
}

// Close cancels the embedded runtime and waits for full resource cleanup.
func (m *Manager) Close() error {
	m.mu.RLock()
	cancel := m.cancel
	m.mu.RUnlock()
	// Closing an unstarted manager is a safe no-op.
	if cancel == nil {
		return nil
	}
	cancel()
	<-m.done
	return nil
}

// run starts the in-process Harnest runtime, publishes its in-memory transport, and closes it on cancellation.
func (m *Manager) run(ctx context.Context) {
	// Skip startup if the parent context was already cancelled before initialization began.
	if ctx.Err() != nil {
		m.set("unavailable", "Fused Agent stopped")
		return
	}
	rt, err := fusedagent.Start(ctx, fusedagent.Config{
		GatewayURL:      m.options.GatewayURL,
		GatewayKey:      m.options.GatewayKey,
		Model:           m.options.Model,
		IdentityKey:     m.options.IdentityKey,
		RegistryGateway: strings.EqualFold(strings.TrimSpace(m.options.RegistryGateway), "true"),
	})
	// Surface configuration or embedded initialization errors without failing Engine startup.
	if err != nil {
		m.set("unavailable", err.Error())
		return
	}
	m.mu.Lock()
	m.runtime = rt
	m.handler = rt.Handler()
	m.transport = rt.RoundTripper()
	m.endpoint = inProcessEndpoint
	m.status = Status{State: "ready"}
	m.mu.Unlock()

	<-ctx.Done()
	m.set("unavailable", "Fused Agent stopped")
	_ = rt.Close()
}
