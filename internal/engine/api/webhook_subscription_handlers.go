package api

import "sync"

var (
	webhookLifecycleWakeMu sync.RWMutex
	webhookLifecycleWakeFn func()
)

// SetWebhookLifecycleWake registers an optional callback invoked after managed
// webhook reconciliation so background lifecycle workers wake immediately.
func SetWebhookLifecycleWake(fn func()) {
	webhookLifecycleWakeMu.Lock()
	defer webhookLifecycleWakeMu.Unlock()
	webhookLifecycleWakeFn = fn
}

// notifyWebhookLifecycleWake invokes the registered lifecycle worker wake callback if present.
func notifyWebhookLifecycleWake() {
	webhookLifecycleWakeMu.RLock()
	fn := webhookLifecycleWakeFn
	webhookLifecycleWakeMu.RUnlock()
	// Skip notification cleanly when no background worker is attached (for example in unit tests).
	if fn != nil {
		fn()
	}
}
