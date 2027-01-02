package sandbox

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

// TestPublishWebhookEvent_SubjectUsesSixSegmentBucketLayout verifies inbound webhook deliveries
// publish strictly onto webhooks.<account_id>.<bucket_id>.<service_id>.<webhook_name>.<event_name>.
func TestPublishWebhookEvent_SubjectUsesSixSegmentBucketLayout(t *testing.T) {
	var gotMsg *nats.Msg
	origPublish := webhookPublishFunc
	webhookPublishFunc = func(msg *nats.Msg) error {
		gotMsg = msg
		return nil
	}
	defer func() { webhookPublishFunc = origPublish }()

	accountID := uuid.New()
	bucketID := uuid.New()
	serviceID := uuid.New()
	config := &webhookConfig{
		RegistrationID: uuid.New(),
		AccountID:      accountID.String(),
		BucketID:       bucketID,
		ServiceID:      serviceID.String(),
		Name:           "team-x-webhooks",
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/webhook/bwh_abc", nil)

	publishWebhookEvent(w, r, []byte(`{}`), "bwh_abc", "issue.created", config)

	// Confirm HTTP 200 and exact 6-segment bucket-isolated subject with Nats-Msg-Id set.
	if w.Code != http.StatusOK || gotMsg == nil {
		t.Fatalf("status=%d msg=%v, want 200 and published message", w.Code, gotMsg != nil)
	}
	want := "webhooks." + accountID.String() + "." + bucketID.String() + "." + serviceID.String() + ".team-x-webhooks.issue.created"
	if gotMsg.Subject != want {
		t.Fatalf("subject = %q, want %q", gotMsg.Subject, want)
	}
	if gotMsg.Header.Get(nats.MsgIdHdr) == "" || gotMsg.Header.Get("X-Fused-Bucket-ID") != bucketID.String() {
		t.Fatalf("missing expected dedupe/bucket headers: %+v", gotMsg.Header)
	}
}

// TestPublishWebhookEvent_IsolatesBucketsAndWebhookNames verifies distinct buckets and distinct
// named webhooks within one bucket publish to distinct 6-segment subjects.
func TestPublishWebhookEvent_IsolatesBucketsAndWebhookNames(t *testing.T) {
	var subjects []string
	origPublish := webhookPublishFunc
	webhookPublishFunc = func(msg *nats.Msg) error {
		subjects = append(subjects, msg.Subject)
		return nil
	}
	defer func() { webhookPublishFunc = origPublish }()

	accountID := uuid.New().String()
	serviceID := uuid.New().String()
	bucketA := uuid.New()
	bucketB := uuid.New()
	r := httptest.NewRequest(http.MethodPost, "/webhook/bwh_abc", nil)

	publishWebhookEvent(httptest.NewRecorder(), r, []byte(`{}`), "bwh_a", "push", &webhookConfig{AccountID: accountID, BucketID: bucketA, ServiceID: serviceID, Name: "team-x-webhooks"})
	publishWebhookEvent(httptest.NewRecorder(), r, []byte(`{}`), "bwh_b", "push", &webhookConfig{AccountID: accountID, BucketID: bucketA, ServiceID: serviceID, Name: "team-y-webhooks"})
	publishWebhookEvent(httptest.NewRecorder(), r, []byte(`{}`), "bwh_c", "push", &webhookConfig{AccountID: accountID, BucketID: bucketB, ServiceID: serviceID, Name: "team-x-webhooks"})

	// Three distinct (bucket, name) combinations must produce three distinct NATS subjects.
	if len(subjects) != 3 || subjects[0] == subjects[1] || subjects[0] == subjects[2] || subjects[1] == subjects[2] {
		t.Fatalf("expected three distinct bucket/name subjects, got %#v", subjects)
	}
}

// TestPublishWebhookEvent_RejectsWildcardEventName proves unsafe NATS wildcards fail closed before publishing.
func TestPublishWebhookEvent_RejectsWildcardEventName(t *testing.T) {
	published := false
	origPublish := webhookPublishFunc
	webhookPublishFunc = func(*nats.Msg) error {
		published = true
		return nil
	}
	defer func() { webhookPublishFunc = origPublish }()

	config := &webhookConfig{
		AccountID: uuid.NewString(),
		BucketID:  uuid.New(),
		ServiceID: uuid.NewString(),
		Name:      "default",
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/webhook/bwh_abc", nil)

	publishWebhookEvent(w, r, []byte(`{}`), "bwh_abc", "invoice.*", config)

	// Wildcard event names must be rejected with HTTP 400 and never reach JetStream.
	if w.Code != http.StatusBadRequest || published {
		t.Fatalf("wildcard event publish: status=%d published=%v, want 400 and false", w.Code, published)
	}
}
