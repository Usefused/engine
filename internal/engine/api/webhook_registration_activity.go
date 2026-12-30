package api

import (
	"context"
	"fmt"

	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// storeFilter carries only validated scope and filters into canonical SQL reporting.
func (f webhookAnalyticsFilter) storeFilter(accountID uuid.UUID) store.WebhookActivityFilter {
	return store.WebhookActivityFilter{AccountID: accountID, ServiceID: f.serviceID, RegistrationID: f.registrationID,
		EventName: f.eventName, Status: f.status, Limit: f.limit, Offset: f.offset, StartDate: f.startDate, EndDate: f.endDate}
}

// readWebhookEvents never broadens an exact-registration query when an alternate store lacks support.
func readWebhookEvents(ctx context.Context, s store.Store, filter store.WebhookActivityFilter) ([]models.WebhookEvent, int64, error) {
	// Current PostgreSQL stores use one predicate builder for scoped and service-wide reads.
	if reader, ok := s.(store.WebhookActivityReader); ok {
		return reader.ListWebhookActivity(ctx, filter)
	}
	// Older adapters may serve service Activity, but cannot silently answer a narrower request with all events.
	if filter.RegistrationID != nil || filter.Status != "" {
		return nil, 0, fmt.Errorf("registration activity is unavailable")
	}
	return s.ListWebhookEventsByService(ctx, filter.AccountID, filter.ServiceID, filter.EventName, filter.Limit, filter.Offset, filter.StartDate, filter.EndDate)
}

// readWebhookAnalytics applies the same fail-closed adapter contract as the receipt list.
func readWebhookAnalytics(ctx context.Context, s store.Store, filter store.WebhookActivityFilter) (models.WebhookAnalytics, error) {
	// A supported reader aggregates precisely the receipts admitted by the shared predicate builder.
	if reader, ok := s.(store.WebhookActivityReader); ok {
		return reader.GetWebhookActivityAnalytics(ctx, filter)
	}
	// Unsupported scope is an explicit error, never a service-wide success-shaped aggregate.
	if filter.RegistrationID != nil || filter.Status != "" {
		return models.WebhookAnalytics{}, fmt.Errorf("registration analytics are unavailable")
	}
	return s.GetWebhookAnalytics(ctx, filter.AccountID, filter.ServiceID, filter.EventName, filter.StartDate, filter.EndDate)
}
