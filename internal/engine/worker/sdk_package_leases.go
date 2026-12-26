package worker

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	defaultSDKPackageLeaseInterval = 6 * time.Hour
	defaultSDKPackageLeaseJitter   = 15 * time.Minute
	defaultSDKPackageLeaseTimeout  = 15 * time.Second
)

type SDKPackageLeaseStore interface {
	ListSDKPackageLeaseRenewals(context.Context, uuid.UUID, int) ([]models.SDKPackageLeaseRenewal, error)
}

type SDKPackageLeaseClient interface {
	RenewSDKPackageLeases(context.Context, []models.SDKPackageLeaseRenewal) (int64, error)
}

// AppSDKArtifactLeaseStore lists ready per-language v2 app SDK artifacts in keyset order for lease renewal.
type AppSDKArtifactLeaseStore interface {
	ListAppSDKArtifactLeaseRenewals(context.Context, uuid.UUID, string, int) ([]models.AppSDKArtifactLeaseRenewal, error)
}

// AppSDKArtifactLeaseClient renews per-language v2 app SDK artifact leases with Registry.
type AppSDKArtifactLeaseClient interface {
	RenewAppSDKArtifactLeases(context.Context, []models.AppSDKArtifactLeaseRenewal) (int64, error)
}

type SDKPackageLeaseOptions struct {
	Interval       time.Duration
	MaxJitter      time.Duration
	BatchSize      int
	RequestTimeout time.Duration
}

type SDKPackageLeaseWorker struct {
	store              SDKPackageLeaseStore
	client             SDKPackageLeaseClient
	opts               SDKPackageLeaseOptions
	resumeAt           uuid.UUID
	resumeArtifactApp  uuid.UUID
	resumeArtifactLang string
	lifecycle          *workerLifecycle
}

// NewSDKPackageLeaseWorker constructs a non-running lease renewal worker with bounded options.
func NewSDKPackageLeaseWorker(store SDKPackageLeaseStore, client SDKPackageLeaseClient, opts SDKPackageLeaseOptions) *SDKPackageLeaseWorker {
	return &SDKPackageLeaseWorker{
		store: store, client: client, opts: normalizeSDKPackageLeaseOptions(opts), lifecycle: newDeferredLifecycle(),
	}
}

func normalizeSDKPackageLeaseOptions(opts SDKPackageLeaseOptions) SDKPackageLeaseOptions {
	if opts.Interval <= 0 {
		opts.Interval = defaultSDKPackageLeaseInterval
	}
	if opts.MaxJitter < 0 {
		opts.MaxJitter = 0
	} else if opts.MaxJitter == 0 && opts.Interval == defaultSDKPackageLeaseInterval {
		opts.MaxJitter = defaultSDKPackageLeaseJitter
	}
	if opts.BatchSize <= 0 || opts.BatchSize > models.SDKPackageLeaseBatchLimit {
		opts.BatchSize = models.SDKPackageLeaseBatchLimit
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = defaultSDKPackageLeaseTimeout
	}
	return opts
}

// Start launches an immediate lease renewal pass followed by jittered polling.
func (w *SDKPackageLeaseWorker) Start(ctx context.Context) {
	// Skip launching if required store or Registry client dependencies are absent.
	if w == nil || w.store == nil || w.client == nil {
		return
	}
	w.lifecycle.start(ctx, w.run)
}

// Stop cancels lease renewal polling and drains any in-flight renewal call.
func (w *SDKPackageLeaseWorker) Stop(ctx context.Context) {
	// Nil workers are valid when lease renewal is disabled.
	if w == nil {
		return
	}
	w.lifecycle.stop(ctx)
}

func (w *SDKPackageLeaseWorker) run(ctx context.Context) {
	defer close(w.lifecycle.done)
	w.renew(ctx, "startup")
	timer := time.NewTimer(w.nextInterval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			w.renew(ctx, "periodic")
			timer.Reset(w.nextInterval())
		}
	}
}

func (w *SDKPackageLeaseWorker) renew(ctx context.Context, trigger string) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.sdk_package_leases.renew")
	defer span.End()
	span.SetAttributes(attribute.String("actor.type", "engine"), attribute.String("renewal.trigger", trigger))

	requested, renewed, batches, err := w.renewPages(ctx)
	span.SetAttributes(
		attribute.Int("sdk_package.requested", requested),
		attribute.Int64("sdk_package.renewed", renewed),
		attribute.Int("sdk_package.batches", batches),
	)
	if err != nil {
		w.recordRenewalError(ctx, span, trigger, "sdk_package.resume_after", w.resumeAt.String(), "Failed to renew SDK package leases", err)
		return
	}
	// Renew per-language v2 app SDK artifact leases independently when both store and client support them.
	artReq, artRen, artBatches, artErr := w.renewArtifactPages(ctx)
	if artErr != nil || artBatches > 0 {
		span.SetAttributes(
			attribute.Int("app_sdk_artifact.requested", artReq),
			attribute.Int64("app_sdk_artifact.renewed", artRen),
			attribute.Int("app_sdk_artifact.batches", artBatches),
		)
	}
	// Report artifact renewal failures with the artifact keyset cursor rather than the legacy SDK cursor.
	if artErr != nil {
		cursor := fmt.Sprintf("%s/%s", w.resumeArtifactApp, w.resumeArtifactLang)
		w.recordRenewalError(ctx, span, trigger, "app_sdk_artifact.resume_after", cursor, "Failed to renew app SDK artifact leases", artErr)
		return
	}
	span.SetStatus(codes.Ok, "SDK package leases renewed")
}

func (w *SDKPackageLeaseWorker) renewPages(ctx context.Context) (int, int64, int, error) {
	requested, renewed, batches := 0, int64(0), 0
	for {
		apps, err := w.loadPage(ctx)
		if err != nil {
			return requested, renewed, batches, err
		}
		if len(apps) == 0 {
			w.resumeAt = uuid.Nil
			return requested, renewed, batches, nil
		}
		count, err := w.renewPage(ctx, apps)
		if err != nil {
			return requested, renewed, batches, err
		}
		requested += len(apps)
		renewed += count
		batches++
		w.resumeAt = apps[len(apps)-1].AppID
		if len(apps) < w.opts.BatchSize {
			w.resumeAt = uuid.Nil
			return requested, renewed, batches, nil
		}
	}
}

func (w *SDKPackageLeaseWorker) loadPage(ctx context.Context) ([]models.SDKPackageLeaseRenewal, error) {
	requestCtx, cancel := context.WithTimeout(ctx, w.opts.RequestTimeout)
	defer cancel()
	apps, err := w.store.ListSDKPackageLeaseRenewals(requestCtx, w.resumeAt, w.opts.BatchSize)
	if err != nil {
		return nil, fmt.Errorf("list SDK package leases after %s: %w", w.resumeAt, err)
	}
	return apps, nil
}

func (w *SDKPackageLeaseWorker) renewPage(ctx context.Context, apps []models.SDKPackageLeaseRenewal) (int64, error) {
	requestCtx, cancel := context.WithTimeout(ctx, w.opts.RequestTimeout)
	defer cancel()
	renewed, err := w.client.RenewSDKPackageLeases(requestCtx, apps)
	if err != nil {
		return 0, fmt.Errorf("renew SDK package lease batch after %s: %w", w.resumeAt, err)
	}
	return renewed, nil
}

// renewArtifactPages renews ready v2 app SDK artifact leases in bounded keyset batches.
func (w *SDKPackageLeaseWorker) renewArtifactPages(ctx context.Context) (int, int64, int, error) {
	artStore, okStore := w.store.(AppSDKArtifactLeaseStore)
	artClient, okClient := w.client.(AppSDKArtifactLeaseClient)
	// Skip v2 artifact lease renewal when either dependency only implements legacy SDK packages.
	if !okStore || !okClient {
		return 0, 0, 0, nil
	}
	requested, renewed, batches := 0, int64(0), 0
	for {
		entries, err := w.loadArtifactPage(ctx, artStore)
		if err != nil {
			return requested, renewed, batches, err
		}
		// Reset cursor when a full sweep reaches the end of ready artifacts.
		if len(entries) == 0 {
			w.resumeArtifactApp = uuid.Nil
			w.resumeArtifactLang = ""
			return requested, renewed, batches, nil
		}
		count, err := w.renewArtifactPage(ctx, artClient, entries)
		if err != nil {
			return requested, renewed, batches, err
		}
		requested += len(entries)
		renewed += count
		batches++
		last := entries[len(entries)-1]
		w.resumeArtifactApp = last.AppID
		w.resumeArtifactLang = last.TargetLanguage
		// Short page marks the end of the snapshot; reset cursor for the next periodic sweep.
		if len(entries) < w.opts.BatchSize {
			w.resumeArtifactApp = uuid.Nil
			w.resumeArtifactLang = ""
			return requested, renewed, batches, nil
		}
	}
}

// loadArtifactPage reads one bounded keyset page of ready v2 app SDK artifact leases.
func (w *SDKPackageLeaseWorker) loadArtifactPage(ctx context.Context, artStore AppSDKArtifactLeaseStore) ([]models.AppSDKArtifactLeaseRenewal, error) {
	requestCtx, cancel := context.WithTimeout(ctx, w.opts.RequestTimeout)
	defer cancel()
	entries, err := artStore.ListAppSDKArtifactLeaseRenewals(requestCtx, w.resumeArtifactApp, w.resumeArtifactLang, w.opts.BatchSize)
	if err != nil {
		return nil, fmt.Errorf("list app SDK artifact leases after %s/%s: %w", w.resumeArtifactApp, w.resumeArtifactLang, err)
	}
	return entries, nil
}

// renewArtifactPage submits one bounded batch of v2 app SDK artifact lease renewals to Registry.
func (w *SDKPackageLeaseWorker) renewArtifactPage(ctx context.Context, artClient AppSDKArtifactLeaseClient, entries []models.AppSDKArtifactLeaseRenewal) (int64, error) {
	requestCtx, cancel := context.WithTimeout(ctx, w.opts.RequestTimeout)
	defer cancel()
	renewed, err := artClient.RenewAppSDKArtifactLeases(requestCtx, entries)
	if err != nil {
		return 0, fmt.Errorf("renew app SDK artifact lease batch after %s/%s: %w", w.resumeArtifactApp, w.resumeArtifactLang, err)
	}
	return renewed, nil
}

// recordRenewalError records span metadata and logs a structured warning using the failing sweep's cursor.
func (w *SDKPackageLeaseWorker) recordRenewalError(ctx context.Context, span trace.Span, trigger, cursorAttr, cursor, msg string, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	span.SetAttributes(attribute.String(cursorAttr, cursor))
	slog.WarnContext(ctx, msg,
		slog.String("trigger", trigger), slog.String("resume_after", cursor), slog.Any("error", err))
}

func (w *SDKPackageLeaseWorker) nextInterval() time.Duration {
	if w.opts.MaxJitter <= 0 {
		return w.opts.Interval
	}
	offset := time.Duration(rand.Int64N(int64(2*w.opts.MaxJitter)+1)) - w.opts.MaxJitter
	delay := w.opts.Interval + offset
	if delay <= 0 {
		return time.Second
	}
	return delay
}
