package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

func TestValidateCallbackURL(t *testing.T) {
	for _, value := range []string{"", "http://127.0.0.1:9000/hook", "https://example.com/a?b=c"} {
		if err := ValidateCallbackURL(value); err != nil {
			t.Errorf("ValidateCallbackURL(%q) = %v, want nil", value, err)
		}
	}
	for _, value := range []string{"ftp://example.com", "example.com/hook", "http://", "/relative", "javascript:alert(1)"} {
		if err := ValidateCallbackURL(value); err == nil {
			t.Errorf("ValidateCallbackURL(%q) = nil, want error", value)
		}
	}
}

func TestWebhookSignatureIsHMACOfTimestampAndBody(t *testing.T) {
	// HMAC-SHA256("secret", "1700000000.{}"), computed independently with Python's hmac module.
	const want = "sha256=b8569b78799ff9e3cbff0fc2d63a33a2b57f3282abd07c37ae5e8e7d79a5f163"
	got := WebhookSignature("secret", "1700000000", []byte("{}"))
	if got != want {
		t.Fatalf("signature = %q, want %q", got, want)
	}
	if WebhookSignature("other", "1700000000", []byte("{}")) == got || WebhookSignature("secret", "1700000001", []byte("{}")) == got {
		t.Fatal("signature must depend on secret and timestamp")
	}
}

// A failing receiver is retried; the delivery that succeeds is recorded and carries a valid signature.
func TestDeliverWebhookRetriesAndSigns(t *testing.T) {
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	previous := webhookRetryDelays
	webhookRetryDelays = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	defer func() { webhookRetryDelays = previous }()

	var calls atomic.Int32
	type delivery struct {
		header http.Header
		body   []byte
	}
	received := make(chan delivery, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		received <- delivery{r.Header.Clone(), body}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	tasks := NewTaskService(repo, &AIService{images: NewImageService(repo, &config.Config{})}, &config.Config{Version: "test"})
	now := time.Now().UTC()
	task, err := repo.SaveTask(context.Background(), repository.Task{OwnerID: "owner", Title: "t", Type: "image_generation", Status: "success", Prompt: "p", Model: "m", Size: "1024x1024", Quality: "auto", CallbackURL: server.URL, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	tasks.deliverWebhook(Identity{ID: "owner", Secret: "key-123"}, task)

	if got := calls.Load(); got != 2 {
		t.Fatalf("receiver called %d times, want 2 (one failure, one success)", got)
	}
	got := <-received
	if got.header.Get("X-ChatGPT2API-Event") != "image.task.succeeded" || got.header.Get("X-ChatGPT2API-Delivery-Attempt") != "2" {
		t.Fatalf("unexpected headers: %v", got.header)
	}
	if want := WebhookSignature("key-123", got.header.Get("X-ChatGPT2API-Timestamp"), got.body); got.header.Get("X-ChatGPT2API-Signature") != want {
		t.Fatalf("signature %q, want %q", got.header.Get("X-ChatGPT2API-Signature"), want)
	}
	var payload struct {
		Event string         `json:"event"`
		Task  map[string]any `json:"task"`
	}
	if err := json.Unmarshal(got.body, &payload); err != nil || payload.Event != "image.task.succeeded" || payload.Task["id"] != float64(task.ID) {
		t.Fatalf("payload = %s (%v)", got.body, err)
	}
	stored, err := repo.Task(context.Background(), "owner", task.ID)
	if err != nil || stored.CallbackStatus != "delivered" {
		t.Fatalf("callback_status = %q (%v), want delivered", stored.CallbackStatus, err)
	}
	// Recording the delivery must not touch updated_at: the task list is ordered by it.
	if !stored.UpdatedAt.Equal(now) {
		t.Fatalf("updated_at changed from %v to %v", now, stored.UpdatedAt)
	}
}

// When every attempt fails, the last error is recorded instead of "delivered".
func TestDeliverWebhookRecordsFailure(t *testing.T) {
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	previous := webhookRetryDelays
	webhookRetryDelays = []time.Duration{5 * time.Millisecond}
	defer func() { webhookRetryDelays = previous }()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer server.Close()

	tasks := NewTaskService(repo, &AIService{images: NewImageService(repo, &config.Config{})}, &config.Config{})
	now := time.Now().UTC()
	task, _ := repo.SaveTask(context.Background(), repository.Task{OwnerID: "o", Title: "t", Type: "image_generation", Status: "error", Error: "boom", Prompt: "p", Model: "m", Size: "s", Quality: "q", CallbackURL: server.URL, CreatedAt: now, UpdatedAt: now})
	tasks.deliverWebhook(Identity{ID: "o", Secret: "k"}, task)
	stored, _ := repo.Task(context.Background(), "o", task.ID)
	if stored.CallbackStatus != "failed: HTTP 500" {
		t.Fatalf("callback_status = %q, want failed: HTTP 500", stored.CallbackStatus)
	}
}
