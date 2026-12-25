package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

// newFallbackAI builds an AIService with an empty ChatGPT pool (so every ChatGPT image fails)
// and a fake Muse sidecar that returns a PNG for each image request.
func newFallbackAI(t *testing.T, fallback bool) (*AIService, *atomic.Int32) {
	t.Helper()
	t.Chdir(t.TempDir())
	var calls atomic.Int32
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	png.Encode(&buf, img)
	encoded := base64.StdEncoding.EncodeToString(buf.Bytes())
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path != "/v1/images/generations" || body["model"] != "muse-image-2.0" {
			t.Errorf("unexpected sidecar call %s %v", r.URL.Path, body)
		}
		calls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"account": "acc1", "data": []map[string]any{{"b64_json": encoded}}})
	}))
	t.Cleanup(sidecar.Close)
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	muse := config.MuseSettings{Enabled: true, BaseURL: sidecar.URL, APIKey: "k", ImageFallback: fallback, FallbackModel: "muse-image-2.0", FallbackConcurrency: 2, FallbackQueueSize: 5}
	cfg := &config.Config{Muse: muse, ImageModelName: "gpt-image-2", Image: config.ImageSettings{RetentionDays: 30}}
	proxy := NewProxyService(cfg)
	accounts := NewAccountService(repo, proxy)
	ai := NewAIService(accounts, NewCatalogService(accounts, proxy, cfg), NewImageService(repo, cfg), NewLogService(repo), proxy, cfg)
	return ai, &calls
}

func fallbackRequest(count int) ImageRequest {
	return ImageRequest{Prompt: "a cat", Model: "gpt-image-2", Count: count, ResponseFormat: "url", BaseURL: "http://local"}
}

func TestImageFallbackToMuseWhenChatGPTFails(t *testing.T) {
	ai, calls := newFallbackAI(t, true)
	log := ai.logs.NewCallLog(Identity{ID: "k"}, "/v1/images/generations", "gpt-image-2", "test ", "a cat", time.Now())
	results, err := ai.Images(context.Background(), fallbackRequest(2), log)
	if err != nil {
		t.Fatalf("fallback should succeed: %v", err)
	}
	if len(results) != 2 || calls.Load() != 2 {
		t.Fatalf("results=%d muse calls=%d, want 2 and 2", len(results), calls.Load())
	}
	for _, r := range results {
		if r.Provider != "muse" || r.URL == "" || !r.Local {
			t.Fatalf("fallback result %+v", r)
		}
	}
	today := ai.MuseStats(context.Background())["images_today"].(map[string]any)
	if today["total"] != 2 || today["by_account"].(map[string]int)["acc1"] != 2 {
		t.Fatalf("images today %v, want 2 on acc1", today)
	}
	if stats := ai.FallbackStats(); stats["served"] != int64(2) || stats["running"] != 0 {
		t.Fatalf("stats %v", stats)
	}
}

func TestImageFallbackOffKeepsChatGPTError(t *testing.T) {
	ai, calls := newFallbackAI(t, false)
	log := ai.logs.NewCallLog(Identity{ID: "k"}, "/v1/images/generations", "gpt-image-2", "test ", "a cat", time.Now())
	if _, err := ai.Images(context.Background(), fallbackRequest(1), log); err == nil {
		t.Fatal("empty ChatGPT pool must fail without fallback")
	}
	if calls.Load() != 0 {
		t.Fatal("Muse must not be called when fallback is off")
	}
}

func TestImageFallbackSkipsPinnedAndMaskedRequests(t *testing.T) {
	ai, calls := newFallbackAI(t, true)
	log := ai.logs.NewCallLog(Identity{ID: "k"}, "/v1/images/generations", "gpt-image-2", "test ", "a cat", time.Now())
	if _, err := ai.Images(WithPinnedAccount(context.Background(), "a@x.test"), fallbackRequest(1), log); err == nil {
		t.Fatal("a pinned request must not fall back")
	}
	masked := fallbackRequest(1)
	masked.Images, masked.Masks = [][]byte{{1}}, [][]byte{{1}}
	if ai.canFallback(context.Background(), masked) {
		t.Fatal("mask edits must not fall back")
	}
	if calls.Load() != 0 {
		t.Fatalf("Muse called %d times", calls.Load())
	}
}

func TestFallbackQueueLimits(t *testing.T) {
	q := newFallbackQueue()
	ctx := context.Background()
	release1, err := q.acquire(ctx, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	// One slot busy: the next caller waits; a third finds the queue full.
	got := make(chan error, 1)
	go func() {
		release, err := q.acquire(ctx, 1, 1)
		if err == nil {
			release()
		}
		got <- err
	}()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		q.mu.Lock()
		waiting := q.waiting
		q.mu.Unlock()
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second caller never queued")
		}
	}
	if _, err := q.acquire(ctx, 1, 1); !errors.Is(err, errFallbackQueueFull) {
		t.Fatalf("third caller = %v, want queue full", err)
	}
	release1()
	if err := <-got; err != nil {
		t.Fatalf("queued caller = %v", err)
	}
	// A waiting caller whose context ends leaves the queue.
	release, _ := q.acquire(ctx, 1, 1)
	cancelled, cancel := context.WithCancel(ctx)
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := q.acquire(cancelled, 1, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter = %v", err)
	}
	release()
	if q.waiting != 0 || q.running != 0 {
		t.Fatalf("queue not empty: running=%d waiting=%d", q.running, q.waiting)
	}
}

func TestPoolRemainingIsNullWithoutDailyCap(t *testing.T) {
	accounts, _ := newPinTestPool(t)
	summary, err := accounts.PoolStatus(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(summary.Accounts[0])
	if !strings.Contains(string(data), `"remaining":null`) {
		t.Fatalf("without a daily cap remaining must be null: %s", data)
	}
	if left := capRemaining(120, 67); left == nil || *left != 53 {
		t.Fatalf("capRemaining(120, 67) = %v", left)
	}
}
