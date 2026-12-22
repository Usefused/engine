package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/entitlement"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
)

// TestMutationVisibilityUsesWriteRoute prevents a Cloud catalog match from confirming a missing Local mutation.
func TestMutationVisibilityUsesWriteRoute(t *testing.T) {
	previous := entitlement.LiveEntitlement.Load()
	entitlement.LiveEntitlement.Store(models.RuntimeEntitlement{LocalRegistryEnabled: true})
	defer entitlement.LiveEntitlement.Store(previous)
	service, version := uuid.New(), uuid.New()
	local := NewHTTPRegistryClient("https://local.example.test/graphql", "local-license")
	cloud := NewHTTPRegistryClient("https://cloud.example.test/graphql", "cloud-license")
	// Enable ordinary Cloud fallback so the test would detect a search on the wrong Registry.
	cloud.ConfigureHybridLocalRegistry(local, nil, func(context.Context) bool { return true })
	var destinations []string
	// The Cloud Registry contains matching rows, while Local has no row for the same service.
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var query graphqlQuery
		// The recovery path must issue only a read and select the version identity needed by the plan.
		if err := json.NewDecoder(req.Body).Decode(&query); err != nil || !strings.Contains(query.Query, "query MutationVisibility") ||
			query.Variables["id"] != service.String() || query.Variables["versions"] != true {
			t.Fatalf("unexpected readback: %+v %v", query, err)
		}
		destinations = append(destinations, req.URL.Host)
		body := `{"data":{"servicesByIds":[],"serviceVersions":[]}}`
		// Only an explicit Cloud target can obtain this positive readback.
		if req.URL.Host == "cloud.example.test" {
			body = fmt.Sprintf(`{"data":{"servicesByIds":[{"id":%q,"is_owner":true,"is_public":true}],"serviceVersions":[{"id":%q,"service_id":%q,"name":"old","is_public":false}]}}`, service, version, service)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	local.httpClient.Transport, cloud.httpClient.Transport = transport, transport
	ctx := context.Background()
	empty, err := cloud.FetchMutationVisibility(ctx, service, true, "user-key")
	// A Local miss cannot be converted into a confirmed write via Cloud.
	if err != nil || len(empty.Services) != 0 || len(destinations) != 1 || destinations[0] != "local.example.test" {
		t.Fatalf("unexpected fallback: %+v %v %v", empty, destinations, err)
	}
	snapshot, err := cloud.FetchMutationVisibility(WithRegistryTarget(ctx, RegistrySourceCloud), service, true, "user-key")
	// A pinned Cloud write uses Cloud directly and preserves an explicit private version flag.
	if err != nil || len(destinations) != 2 || destinations[1] != "cloud.example.test" ||
		len(snapshot.Services) != 1 || !snapshot.Services[0].IsOwner || len(snapshot.Versions) != 1 ||
		snapshot.Versions[0].ID != version || snapshot.Versions[0].IsPublic == nil || *snapshot.Versions[0].IsPublic {
		t.Fatalf("unexpected Cloud snapshot: %+v %v %v", snapshot, destinations, err)
	}
}

// TestVisibilityMutationBudget verifies the write deadline without waiting for a real timeout or changing unrelated Registry calls.
func TestVisibilityMutationBudget(t *testing.T) {
	client := NewHTTPRegistryClient("https://registry.example.test/graphql", "test-license")
	original := client.httpClient.Timeout
	var deadlines []time.Time
	// Inspect the actual licensed request to catch a shorter client deadline overriding the context.
	client.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		deadline, ok := req.Context().Deadline()
		// Both service and version mutations need a finite deadline with the licensed identity.
		if !ok || req.Header.Get("X-API-Key") != "test-license" {
			t.Error("unbounded or unlicensed visibility mutation")
		}
		deadlines = append(deadlines, deadline)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"updateServicePublic":true,"updateServiceVersionPublic":true}}`))}, nil
	})
	start := time.Now()
	// A background context must still receive the operation-specific cap.
	if err := client.UpdateServicePublic(context.Background(), uuid.New(), true, "user-key"); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	// Version writes must respect a caller that has less time remaining.
	if err := client.UpdateServiceVersionPublic(short, uuid.New(), "v1", false, "user-key"); err != nil {
		t.Fatal(err)
	}
	want, _ := short.Deadline()
	// One transport call per writer rules out automatic replay after dispatch.
	if len(deadlines) != 2 || deadlines[0].Sub(start) < 29*time.Second || deadlines[0].Sub(start) > 31*time.Second || !deadlines[1].Equal(want) || client.httpClient.Timeout != original {
		t.Fatalf("unexpected visibility deadlines %v or shared timeout %v", deadlines, client.httpClient.Timeout)
	}
}

// TestVersionVisibilityRejectionRequiresExactTarget prevents an unrelated GraphQL failure from unlocking replan.
func TestVersionVisibilityRejectionRequiresExactTarget(t *testing.T) {
	client := NewHTTPRegistryClient("https://registry.example.test/graphql", "test-license")
	// Model the Registry's exact negative ownership response for only one version.
	client.httpClient.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"errors":[{"message":"version \"v1\" not found or not owned by caller"}]}`))}, nil
	})
	for _, version := range []string{"v1", "v2"} {
		err := client.UpdateServiceVersionPublic(context.Background(), uuid.New(), version, false, "user-key")
		var response *RegistryResponseError
		// An error for another target is uncertain even when the prose otherwise matches.
		if !errors.As(err, &response) || response.NotOwned != (version == "v1") {
			t.Fatalf("unexpected classification for %s: %v", version, err)
		}
	}
}
