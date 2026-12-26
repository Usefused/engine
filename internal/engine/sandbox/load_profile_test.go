package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/config"
)

// loadProfileHost simulates a provider with fixed latency so CPU cost of the sandbox dominates the measurement.
type loadProfileHost struct {
	providerDelay time.Duration
}

// Fetch returns a deterministic greeting after the simulated provider delay.
func (host *loadProfileHost) Fetch(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	// Honor invocation cancellation during simulated upstream I/O latency.
	select {
	case <-time.After(host.providerDelay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var request struct {
		Input struct {
			Name string `json:"name"`
		} `json:"input"`
	}
	_ = json.Unmarshal(raw, &request)
	return json.RawMessage(fmt.Sprintf(`{"greeting":"Hello %s"}`, request.Input.Name)), nil
}

// DBGet returns an empty execution document.
func (host *loadProfileHost) DBGet(context.Context) (json.RawMessage, error) {
	return json.RawMessage("null"), nil
}

// DBSet accepts any bounded document without storing it.
func (host *loadProfileHost) DBSet(context.Context, json.RawMessage) error { return nil }

// loadProfileEnvInt reads an integer tuning knob so one binary serves every deployment shape.
func loadProfileEnvInt(name string, fallback int) int {
	value, err := strconv.Atoi(os.Getenv(name))
	// Missing or malformed values keep the documented default rather than silently changing the experiment.
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// cgroupPeakMemory reports the container's peak memory including child processes, or zero when cgroups are unavailable.
func cgroupPeakMemory() uint64 {
	for _, path := range []string{"/sys/fs/cgroup/memory.peak", "/sys/fs/cgroup/memory/memory.max_usage_in_bytes"} {
		raw, err := os.ReadFile(path)
		// Try the next cgroup layout when this one is absent.
		if err != nil {
			continue
		}
		if value, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); err == nil {
			return value
		}
	}
	return 0
}

// TestLoadProfile measures many apps and clients through the production manager; enable with FUSED_LOAD_PROFILE=1.
func TestLoadProfile(t *testing.T) {
	// The profile is long-running and environment-sensitive, so it never runs in ordinary CI.
	if os.Getenv("FUSED_LOAD_PROFILE") != "1" {
		t.Skip("set FUSED_LOAD_PROFILE=1 to run the load profile")
	}
	bundle, err := os.ReadFile(os.Getenv("FUSED_LOAD_BUNDLE"))
	if err != nil {
		t.Fatalf("read FUSED_LOAD_BUNDLE: %v", err)
	}
	families := loadProfileEnvInt("FUSED_LOAD_FAMILIES", 64)
	clients := loadProfileEnvInt("FUSED_LOAD_CLIENTS", 256)
	duration := time.Duration(loadProfileEnvInt("FUSED_LOAD_SECONDS", 15)) * time.Second

	policy := config.DefaultUnifiedAppAdmissionConfig()
	policy.MaxConcurrency = loadProfileEnvInt("FUSED_LOAD_MAX_CONCURRENCY", 16)
	policy.QueueCapacity = loadProfileEnvInt("FUSED_LOAD_QUEUE", 1024)
	policy.QueueTimeoutSeconds = 30
	manager := NewCapabilityWorkerManagerWithConfig(policy)
	defer manager.Close()

	host := &loadProfileHost{providerDelay: 2 * time.Millisecond}
	ctx := context.Background()

	// Warm every family first so cold-start cost is reported separately from steady-state latency.
	warmStart := time.Now()
	for family := range families {
		warmCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := manager.Warm(warmCtx, fmt.Sprintf("family-%d", family), "v1", bundle)
		cancel()
		if err != nil {
			t.Fatalf("warm family %d: %v", family, err)
		}
	}
	warmElapsed := time.Since(warmStart)

	var (
		mu        sync.Mutex
		latencies []time.Duration
		failures  = map[string]int{}
		total     atomic.Int64
	)
	deadline := time.Now().Add(duration)
	var group sync.WaitGroup
	start := time.Now()
	for client := range clients {
		group.Add(1)
		go func(seed int) {
			defer group.Done()
			random := rand.New(rand.NewPCG(uint64(seed), 7))
			local := make([]time.Duration, 0, 1024)
			localFailures := map[string]int{}
			for time.Now().Before(deadline) {
				control, err := NewCapabilityDeterminism()
				if err != nil {
					localFailures["determinism"]++
					continue
				}
				family := random.IntN(families)
				input := json.RawMessage(fmt.Sprintf(`{"name":"client-%d"}`, seed))
				began := time.Now()
				_, runErr := manager.Run(ctx, fmt.Sprintf("family-%d", family), "v1", bundle, "execute", input, host, control, true, nil)
				elapsed := time.Since(began)
				// Failed requests are counted by class and excluded from latency so overload cannot hide as speed.
				if runErr != nil {
					localFailures[runErr.Error()]++
					continue
				}
				local = append(local, elapsed)
				total.Add(1)
			}
			mu.Lock()
			latencies = append(latencies, local...)
			for key, count := range localFailures {
				failures[key] += count
			}
			mu.Unlock()
		}(client)
	}
	group.Wait()
	wall := time.Since(start)

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	percentile := func(p float64) time.Duration {
		// An empty sample means every request failed, which the failure counts below report.
		if len(latencies) == 0 {
			return 0
		}
		return latencies[min(len(latencies)-1, int(float64(len(latencies))*p))]
	}
	t.Logf("LOAD families=%d clients=%d maxConcurrency=%d duration=%s", families, clients, policy.MaxConcurrency, duration)
	t.Logf("LOAD warm_all_families=%s (%.1f ms/family)", warmElapsed.Round(time.Millisecond), float64(warmElapsed.Milliseconds())/float64(families))
	t.Logf("LOAD completed=%d throughput=%.0f req/s", total.Load(), float64(total.Load())/wall.Seconds())
	t.Logf("LOAD latency p50=%s p95=%s p99=%s max=%s", percentile(0.50), percentile(0.95), percentile(0.99), percentile(1.0))
	t.Logf("LOAD failures=%v", failures)
	t.Logf("LOAD cgroup_peak_memory_mib=%.0f", float64(cgroupPeakMemory())/(1<<20))
}
