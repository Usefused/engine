package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

// TestCapabilityWorkerDispatchPreservesConcurrentIsolation exercises sustained concurrent execution across pooled QuickJS WASM instances.
func TestCapabilityWorkerDispatchPreservesConcurrentIsolation(t *testing.T) {
	const callers, requests = 32, 8
	worker, err := startPersistentCapabilityWorker(context.Background(), context.Background(), []byte(managerTestBundle), callers)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.stop()
	control, err := NewCapabilityDeterminism()
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var group sync.WaitGroup
	for caller := range callers {
		group.Add(1)
		// A shared barrier creates contention across the family slot gate and WASM instance pool.
		go func(id int) {
			defer group.Done()
			<-start
			for req := range requests {
				name := fmt.Sprintf("caller-%d-req-%d", id, req)
				input, _ := json.Marshal(map[string]string{"name": name})
				output, runErr := worker.run(context.Background(), "execute", input, &capabilityScriptTestHost{}, control, callers, func() { /* No global scheduler permit is held by this fixture. */ })
				want := fmt.Sprintf(`{"id":%q}`, name)
				if runErr != nil || string(output) != want {
					t.Errorf("caller %d req %d: output=%s want=%s err=%v", id, req, output, want, runErr)
					return
				}
			}
		}(caller)
	}
	close(start)
	group.Wait()
	// Every invocation must return its execution slot cleanly after sustained contention.
	if worker.active() != 0 || len(worker.slots) != 0 {
		t.Fatalf("leaked worker state: active=%d slots=%d", worker.active(), len(worker.slots))
	}
}
