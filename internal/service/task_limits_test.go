package service

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

func TestCallbackAllowed(t *testing.T) {
	allowed := []string{"hooks.example.com", "*.internal.test", "127.0.0.1", "10.0.0.0/8", " ", "::1"}
	for _, value := range []string{
		"https://hooks.example.com/a",
		"https://HOOKS.example.com:8443/a",
		"http://api.internal.test/x",
		"http://127.0.0.1:9000/hook",
		"http://10.20.30.40/hook",
		"http://[::1]:8080/hook",
	} {
		if err := CallbackAllowed(allowed, value); err != nil {
			t.Errorf("CallbackAllowed(%q) = %v, want allowed", value, err)
		}
	}
	for _, value := range []string{
		"https://evil.example.com/a", // not listed
		"http://internal.test/x",     // *.x matches subdomains only
		"http://hooks.example.com.evil.net/a",
		"http://192.168.1.5/hook",    // outside the CIDR
		"http://localhost:9000/hook", // hostnames are not resolved for IP rules
	} {
		if err := CallbackAllowed(allowed, value); !errors.Is(err, ErrCallbackNotAllowed) {
			t.Errorf("CallbackAllowed(%q) = %v, want ErrCallbackNotAllowed", value, err)
		}
	}
	if err := CallbackAllowed(nil, "http://anything.example/x"); err != nil {
		t.Errorf("empty allowlist must allow any host, got %v", err)
	}
	if err := CallbackAllowed([]string{"  "}, "http://anything.example/x"); err != nil {
		t.Errorf("blank-only allowlist must allow any host, got %v", err)
	}
	if err := CallbackAllowed(allowed, "ftp://hooks.example.com"); !errors.Is(err, ErrInvalidCallbackURL) {
		t.Errorf("non-http scheme = %v, want ErrInvalidCallbackURL", err)
	}
}

// newTestTasks builds a TaskService whose image runs fail immediately (unknown model), so
// tests exercise submission logic without contacting ChatGPT.
func newTestTasks(t *testing.T) (*TaskService, *repository.Repository) {
	t.Helper()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	cfg := &config.Config{ImageModelName: "gpt-image-2.6", Image: config.ImageSettings{RetentionDays: 30}}
	ai := &AIService{images: NewImageService(repo, cfg), logs: NewLogService(repo), config: cfg}
	return NewTaskService(repo, ai, cfg), repo
}

func failingRequest(prompt string) ImageRequest {
	return ImageRequest{Prompt: prompt, Model: "not-an-image-model", Count: 1, Quality: "auto", ResponseFormat: "url"}
}

func waitOutcome(t *testing.T, done <-chan TaskOutcome) TaskOutcome {
	t.Helper()
	select {
	case outcome := <-done:
		return outcome
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for task outcome")
		return TaskOutcome{}
	}
}

func TestIdempotencyKeyReplaysTheOriginalTask(t *testing.T) {
	tasks, _ := newTestTasks(t)
	ctx := context.Background()
	caller := Identity{ID: "key-a"}
	options := TaskOptions{IdempotencyKey: "retry-1", Unlimited: true}

	first, err := tasks.SubmitImage(ctx, caller, failingRequest("a fox"), nil, nil, "image_generation", options)
	if err != nil || first.Replayed {
		t.Fatalf("first submit: replayed=%v err=%v", first.Replayed, err)
	}
	waitOutcome(t, first.Done)

	again, err := tasks.SubmitImage(ctx, caller, failingRequest("a fox"), nil, nil, "image_generation", options)
	if err != nil || !again.Replayed || again.Task.ID != first.Task.ID {
		t.Fatalf("retry: replayed=%v id=%d (first %d) err=%v", again.Replayed, again.Task.ID, first.Task.ID, err)
	}
	// A replay of a finished task still delivers its outcome.
	if outcome := waitOutcome(t, again.Done); outcome.Err == nil || outcome.Task.ID != first.Task.ID {
		t.Fatalf("replayed outcome = %+v", outcome)
	}

	if _, err := tasks.SubmitImage(ctx, caller, failingRequest("a different prompt"), nil, nil, "image_generation", options); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Fatalf("reused key with a different prompt = %v, want ErrIdempotencyMismatch", err)
	}
	other, err := tasks.SubmitImage(ctx, Identity{ID: "key-b"}, failingRequest("a fox"), nil, nil, "image_generation", options)
	if err != nil || other.Replayed || other.Task.ID == first.Task.ID {
		t.Fatalf("same key from another caller must create a new task: replayed=%v err=%v", other.Replayed, err)
	}
	waitOutcome(t, other.Done)
}

func TestIdempotencyKeyExpiresAfterWindow(t *testing.T) {
	tasks, repo := newTestTasks(t)
	ctx := context.Background()
	key := "old-key"
	old := time.Now().UTC().Add(-25 * time.Hour)
	stale, err := repo.SaveTask(ctx, repository.Task{OwnerID: "k", Title: "t", Type: "image_generation", Status: "success", Prompt: "p", Model: "m", OutputCount: 1, IdempotencyKey: &key, CreatedAt: old, UpdatedAt: old})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := tasks.SubmitImage(ctx, Identity{ID: "k"}, failingRequest("p"), nil, nil, "image_generation", TaskOptions{IdempotencyKey: key, Unlimited: true})
	if err != nil || fresh.Replayed || fresh.Task.ID == stale.ID {
		t.Fatalf("expired key must start a new task: replayed=%v err=%v", fresh.Replayed, err)
	}
	waitOutcome(t, fresh.Done)
}

func TestDailyImageLimit(t *testing.T) {
	tasks, repo := newTestTasks(t)
	ctx := context.Background()
	now := time.Now().UTC()
	save := func(status string, count int, created time.Time) {
		if _, err := repo.SaveTask(ctx, repository.Task{OwnerID: "k", Title: "t", Type: "image_generation", Status: status, Prompt: "p", Model: "m", OutputCount: count, CreatedAt: created, UpdatedAt: created}); err != nil {
			t.Fatal(err)
		}
	}
	save("success", 3, now.Add(-time.Hour))
	save("error", 4, now.Add(-time.Hour))      // failures don't count
	save("success", 4, now.Add(-30*time.Hour)) // outside the 24h window
	caller := Identity{ID: "k", DailyImageLimit: 4}

	if used, _ := tasks.ImagesUsed24h(ctx, "k"); used != 3 {
		t.Fatalf("ImagesUsed24h = %d, want 3", used)
	}
	request := failingRequest("p")
	request.Count = 2
	var limitErr *LimitError
	if _, err := tasks.SubmitImage(ctx, caller, request, nil, nil, "image_generation", TaskOptions{Unlimited: true}); !errors.As(err, &limitErr) || limitErr.Code != "daily_image_limit_exceeded" {
		t.Fatalf("3 used + 2 requested over a limit of 4 = %v, want daily_image_limit_exceeded", err)
	}
	ok, err := tasks.SubmitImage(ctx, caller, failingRequest("p"), nil, nil, "image_generation", TaskOptions{Unlimited: true})
	if err != nil {
		t.Fatalf("3 used + 1 requested within a limit of 4 = %v, want ok", err)
	}
	waitOutcome(t, ok.Done)
}

func TestMaxConcurrentAppliesEvenToSyncRequests(t *testing.T) {
	tasks, repo := newTestTasks(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for range 2 {
		repo.SaveTask(ctx, repository.Task{OwnerID: "k", Title: "t", Type: "image_generation", Status: "running", Prompt: "p", Model: "m", OutputCount: 1, CreatedAt: now, UpdatedAt: now})
	}
	var limitErr *LimitError
	_, err := tasks.SubmitImage(ctx, Identity{ID: "k", MaxConcurrent: 2}, failingRequest("p"), nil, nil, "image_generation", TaskOptions{Unlimited: true})
	if !errors.As(err, &limitErr) || limitErr.Code != "concurrency_limit_exceeded" {
		t.Fatalf("2 running with max_concurrent=2 = %v, want concurrency_limit_exceeded", err)
	}
	// Without a per-key cap, synchronous calls stay unlimited as before.
	unlimited, err := tasks.SubmitImage(ctx, Identity{ID: "k"}, failingRequest("p"), nil, nil, "image_generation", TaskOptions{Unlimited: true})
	if err != nil {
		t.Fatalf("no cap = %v, want ok", err)
	}
	waitOutcome(t, unlimited.Done)
}

func TestWebhookBlockedWhenAllowlistChanges(t *testing.T) {
	tasks, repo := newTestTasks(t)
	tasks.config.WebhookAllowedHosts = []string{"hooks.example.com"}
	now := time.Now().UTC()
	task, _ := repo.SaveTask(context.Background(), repository.Task{OwnerID: "o", Title: "t", Type: "image_generation", Status: "success", Prompt: "p", Model: "m", CallbackURL: "http://127.0.0.1:1/hook", CreatedAt: now, UpdatedAt: now})
	tasks.deliverWebhook(Identity{ID: "o", Secret: "k"}, task)
	stored, _ := repo.Task(context.Background(), "o", task.ID)
	if stored.CallbackStatus != "blocked: host not in allowed webhook hosts" {
		t.Fatalf("callback_status = %q", stored.CallbackStatus)
	}
}
