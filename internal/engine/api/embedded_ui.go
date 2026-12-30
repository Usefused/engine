package api

import (
	"encoding/json"
	"github.com/Usefused/engine/internal/shared/features"
	"net/http"
	"path"
	"strings"
	"time"
)

const embeddedUIIndex = "index.html"

type EmbeddedUIRuntimeConfig struct {
	ImportedMCPEnabled  bool   `json:"IMPORTED_MCP_ENABLED"`
	BackendURL          string `json:"BACKEND_URL"`
	EnginePublicURL     string `json:"ENGINE_PUBLIC_URL"`
	EnginePublicGRPCURL string `json:"ENGINE_PUBLIC_GRPC_URL"`
}

// EmbeddedUIMiddleware serves the embedded SPA without taking over Engine API
// routes. Real build artifacts are served first because service workers,
// logos, and other root-level files do not live under /assets.
func EmbeddedUIMiddleware(uiFS http.FileSystem, runtimeConfigs ...EmbeddedUIRuntimeConfig) func(http.Handler) http.Handler {
	runtimeConfig := firstEmbeddedUIRuntimeConfig(runtimeConfigs)
	return func(next http.Handler) http.Handler {
		if uiFS == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Connect browser routes are server-rendered runtime handoffs. Letting
			// the SPA fallback claim them would strand provider callbacks and input
			// collection on an unrelated application shell.
			if isEmbeddedUIRuntimeBrowserRoute(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			if !isUIReadMethod(r.Method) {
				next.ServeHTTP(w, r)
				return
			}
			if embeddedUIAssetPath(r.URL.Path) == "env.js" {
				serveEmbeddedUIRuntimeConfig(w, r, runtimeConfig)
				return
			}
			if serveEmbeddedUIFile(w, r, uiFS, embeddedUIAssetPath(r.URL.Path), "asset") {
				return
			}
			if isEmbeddedUINavigation(r) && serveEmbeddedUIFile(w, r, uiFS, embeddedUIIndex, "spa_fallback") {
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// isEmbeddedUIRuntimeBrowserRoute reserves exact Engine-owned browser paths
// without weakening SPA navigation behavior for neighboring workspace routes.
// Management, Minion and MCP authorization and discovery routes are server-rendered
// full-page responses just like the hosted-connect routes above -- a real
// browser navigation to either one sends Accept: text/html with no
// X-API-Key, which is indistinguishable from an ordinary SPA page load, so
// without this exact-path reservation the SPA fallback claims the request
// and oauthAuthorizeHandler/oauthMetadataHandler are never reached.
func isEmbeddedUIRuntimeBrowserRoute(rawPath string) bool {
	// Resource metadata has one route per MCP audience and must remain JSON for browsers too.
	if strings.HasPrefix(rawPath, "/.well-known/oauth-protected-resource/mcp/") {
		return true
	}
	// Reserve only Engine-owned handoffs, leaving ordinary UI navigation intact.
	switch rawPath {
	case "/workspace/connect/input", "/workspace/connect/callback",
		"/oauth/authorize", "/oauth/runtime/authorize", "/.well-known/oauth-authorization-server",
		"/.well-known/jwks.json",
		"/mcp/oauth/authorize", "/.well-known/oauth-authorization-server/mcp/oauth":
		return true
	default:
		// Unreserved routes retain the normal static-asset and SPA fallback behavior.
		return false
	}
}

func firstEmbeddedUIRuntimeConfig(configs []EmbeddedUIRuntimeConfig) EmbeddedUIRuntimeConfig {
	if len(configs) == 0 {
		return EmbeddedUIRuntimeConfig{}
	}
	return configs[0]
}

// serveEmbeddedUIRuntimeConfig publishes the Engine gate without exposing deployment secrets.
func serveEmbeddedUIRuntimeConfig(w http.ResponseWriter, r *http.Request, config EmbeddedUIRuntimeConfig) {
	config.ImportedMCPEnabled = features.ImportedMCPEnabled()
	payload, _ := json.Marshal(config)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// HEAD exposes headers only, as it does for other UI assets.
	if r.Method != http.MethodHead {
		_, _ = w.Write(append(append([]byte("window.__FUSED_ENV="), payload...), ';'))
	}
}

func isUIReadMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func isEmbeddedUINavigation(r *http.Request) bool {
	accept := strings.ToLower(r.Header.Get("Accept"))
	// Browser navigations do not include the Engine API key header, while UI
	// fetches do. Keeping that distinction lets paths like /integrations serve
	// the SPA in a tab and still proxy as JSON from the app.
	return r.Header.Get("X-API-Key") == "" && strings.Contains(accept, "text/html")
}

func embeddedUIAssetPath(rawPath string) string {
	return strings.TrimPrefix(path.Clean("/"+rawPath), "/")
}

func serveEmbeddedUIFile(w http.ResponseWriter, r *http.Request, uiFS http.FileSystem, name string, mode string) bool {
	if name == "" || name == "." {
		return false
	}
	start := time.Now()
	openStart := time.Now()
	file, err := uiFS.Open(name)
	openDur := time.Since(openStart)
	if err != nil {
		return false
	}
	defer file.Close()

	statStart := time.Now()
	info, err := file.Stat()
	statDur := time.Since(statStart)
	if err != nil || info.IsDir() {
		return false
	}

	setEmbeddedUICacheHeaders(w, name)
	setEmbeddedUIServerTiming(w.Header(), embeddedUITiming{
		open:  openDur,
		stat:  statDur,
		ready: time.Since(start),
	})

	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
	return true
}

type embeddedUITiming struct {
	open  time.Duration
	stat  time.Duration
	ready time.Duration
}

func setEmbeddedUIServerTiming(header http.Header, timing embeddedUITiming) {
	header.Set("Server-Timing", strings.Join([]string{
		serverTimingMetric("embedded_ui_open", timing.open),
		serverTimingMetric("embedded_ui_stat", timing.stat),
		serverTimingMetric("embedded_ui_ready", timing.ready),
	}, ", "))
}

func setEmbeddedUICacheHeaders(w http.ResponseWriter, name string) {
	if name == embeddedUIIndex || name == "notification-service-worker.js" {
		// The shell and service worker choose which hashed assets to load, so
		// they must revalidate when a new Engine binary ships a new UI build.
		w.Header().Set("Cache-Control", "no-cache")
		return
	}
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
}
