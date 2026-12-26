package sandbox

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Usefused/engine/internal/engine/executionappvm/qjswasm"
	"github.com/Usefused/engine/internal/shared/workerlimits"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var nextCapabilityWorkerID atomic.Uint64

type persistentCapabilityWorker struct {
	id       uint64
	engine   *qjswasm.Engine
	program  *qjswasm.Program
	queue    chan struct{}
	slots    chan struct{}
	slotCond *sync.Cond
	closed   chan struct{}
	once     sync.Once
	mu       sync.Mutex
	nextID   uint64
	cancels  map[uint64]context.CancelFunc
}

// startPersistentCapabilityWorker compiles and validates one immutable app bundle into QuickJS WASM bytecode.
func startPersistentCapabilityWorker(ctx, lifetime context.Context, bundle []byte, capacity int) (*persistentCapabilityWorker, error) {
	engine, err := capabilityWasmEngine()
	// Reject family warm-up when the shared WASM engine failed to initialize.
	if err != nil {
		return nil, err
	}
	loadCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	// Abort warm compilation if the owning manager shuts down during load.
	stopLifetime := context.AfterFunc(lifetime, cancel)
	defer stopLifetime()

	program, err := engine.Compile(loadCtx, bundle)
	// Syntax errors, external source maps, and oversized bundles never become resident versions.
	if err != nil {
		return nil, err
	}
	// Validate top-level declarations without host authority before admitting any invocations.
	if _, err := engine.Inspect(loadCtx, program); err != nil {
		return nil, err
	}
	worker := &persistentCapabilityWorker{
		id:      nextCapabilityWorkerID.Add(1),
		engine:  engine,
		program: program,
		queue:   make(chan struct{}, workerlimits.Occupancy(capacity)),
		slots:   make(chan struct{}, capacity),
		closed:  make(chan struct{}),
		cancels: make(map[uint64]context.CancelFunc),
	}
	worker.slotCond = sync.NewCond(&worker.mu)
	return worker, nil
}

// run reserves one execution slot and evaluates the cached QuickJS bytecode for the verified entry ID in a fresh isolated WASM realm.
func (worker *persistentCapabilityWorker) run(ctx context.Context, entryID string, input json.RawMessage, host CapabilityScriptHost, control CapabilityDeterminism, limit int, releaseAdmission func()) (json.RawMessage, error) {
	defer releaseAdmission()
	start := time.Now()
	// A closed or saturated family worker returns immediately without running authored code.
	if err := worker.admit(ctx, limit); err != nil {
		return nil, err
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("worker.queue_wait_ms", time.Since(start).Milliseconds()))
	defer func() { <-worker.queue }()

	runCtx, cancel := context.WithCancel(ctx)
	worker.mu.Lock()
	// Recheck closed state under the lock so stop() cannot miss an in-flight cancellation handle.
	if worker.isClosedLocked() {
		worker.releaseSlotLocked()
		worker.mu.Unlock()
		cancel()
		return nil, ErrCapabilityWorkerUnavailable
	}
	worker.nextID++
	id := worker.nextID
	worker.cancels[id] = cancel
	worker.mu.Unlock()

	defer func() {
		cancel()
		worker.mu.Lock()
		delete(worker.cancels, id)
		worker.releaseSlotLocked()
		worker.mu.Unlock()
	}()

	output, err := worker.engine.Run(runCtx, worker.program, entryID, input, host, control)
	// Distinguish worker shutdown from caller cancellation when stop() aborted this invocation.
	if err != nil && worker.isClosed() && ctx.Err() == nil {
		return nil, ErrCapabilityWorkerUnavailable
	}
	return output, err
}

// admit bounds waiting callers and reserves one execution slot for this app family.
func (worker *persistentCapabilityWorker) admit(ctx context.Context, limit int) error {
	// Admit into the bounded per-family queue, aborting immediately on cancellation, retirement, or overflow.
	select {
	case worker.queue <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-worker.closed:
		return ErrCapabilityWorkerUnavailable
	default:
		// A bounded waiting room prevents an overloaded family from accumulating HTTP goroutines.
		return ErrCapabilityWorkerOverloaded
	}
	// A separate slot gate lets a plan change take effect without replacing the cached bytecode.
	if err := worker.reserveSlot(ctx, limit); err != nil {
		<-worker.queue
		return err
	}
	return nil
}

// reserveSlot waits for the live plan ceiling within the configured family worker capacity.
func (worker *persistentCapabilityWorker) reserveSlot(ctx context.Context, limit int) error {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	stopWake := context.AfterFunc(ctx, func() {
		worker.mu.Lock()
		worker.slotCond.Broadcast()
		worker.mu.Unlock()
	})
	defer stopWake()
	for {
		// A canceled or dead request must leave the bounded queue without claiming an execution slot.
		if err := ctx.Err(); err != nil {
			return err
		}
		// Reject queued callers once version promotion or shutdown has closed this worker.
		if worker.isClosedLocked() {
			return ErrCapabilityWorkerUnavailable
		}
		// The mutex makes occupancy checks and slot claims atomic across competing requests.
		if len(worker.slots) < min(limit, cap(worker.slots)) {
			worker.slots <- struct{}{}
			return nil
		}
		worker.slotCond.Wait()
	}
}

// releaseSlotLocked wakes queued calls only after a completed invocation frees capacity.
func (worker *persistentCapabilityWorker) releaseSlotLocked() {
	// Guard the channel receive so defensive cleanup paths cannot deadlock on an already-empty slot buffer.
	select {
	case <-worker.slots:
	default:
	}
	worker.slotCond.Broadcast()
}

// active reports currently executing invocations for this family version.
func (worker *persistentCapabilityWorker) active() int {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return len(worker.cancels)
}

// isClosed reports whether this cached family worker has been retired.
func (worker *persistentCapabilityWorker) isClosed() bool {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return worker.isClosedLocked()
}

// isClosedLocked checks retirement state while the worker mutex is held.
func (worker *persistentCapabilityWorker) isClosedLocked() bool {
	// Non-blocking channel read observes retirement without acquiring additional locks.
	select {
	case <-worker.closed:
		return true
	default:
		return false
	}
}

// stop retires this cached family worker and cancels any still-running invocations.
func (worker *persistentCapabilityWorker) stop() {
	worker.once.Do(func() {
		worker.mu.Lock()
		close(worker.closed)
		cancels := make([]context.CancelFunc, 0, len(worker.cancels))
		for _, cancel := range worker.cancels {
			cancels = append(cancels, cancel)
		}
		worker.slotCond.Broadcast()
		worker.mu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
	})
}
