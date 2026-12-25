package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/muse"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

func (s *TaskService) MuseImage(model string) *muse.Client {
	if model == "" || model == "auto" {
		model = s.config.ImageModelName
	}
	if s.ai.Muse.IsImageModel(model) {
		return s.ai.Muse
	}
	return nil
}

func (s *AIService) museImages(ctx context.Context, r ImageRequest, log *CallLog) (results []ImageResult, err error) {
	detail := map[string]any{"account_email": "muse"}
	defer func() {
		if err != nil {
			detail["error"] = err.Error()
			log.Save("failed", "failed", detail)
			return
		}
		log.Save("completed", "success", detail)
	}()
	if !s.Muse.Enabled() {
		return nil, &ImageError{Err: errors.New("Muse is disabled"), Status: 400, Code: "muse_disabled"}
	}
	if PinnedAccount(ctx) != "" || r.AccountID != nil && r.AccountID != "" {
		return nil, &ImageError{Err: errors.New("Choosing an account isn't supported for Muse models yet"), Status: 400, Code: "account_pin_unsupported"}
	}
	urls := []string{}
	for range r.Count {
		result, e := s.museImage(ctx, r, r.Model)
		if e != nil {
			return nil, e
		}
		results = append(results, result)
		urls = append(urls, result.URL)
	}
	detail["urls"] = urls
	return results, nil
}

// museImage generates and stores one image on Muse with the given model.
func (s *AIService) museImage(ctx context.Context, r ImageRequest, model string) (ImageResult, error) {
	req := muse.ImageCall{Prompt: r.Prompt, Model: model, Size: r.Size, AspectRatio: r.AspectRatio, Images: r.Images}
	call, cancel := context.WithTimeout(ctx, 15*time.Minute)
	made, err := s.Muse.GenerateImage(call, req)
	cancel()
	if err != nil {
		failure := &ImageError{Err: err, Status: http.StatusBadGateway, Code: "muse_unavailable", AccountEmail: "muse"}
		var upstream *muse.Error
		if errors.As(err, &upstream) {
			if upstream.Status == 401 {
				failure.Code = "muse_account_invalid"
			} else {
				failure.Status, failure.Code = upstream.Status, "muse_error"
			}
		}
		return ImageResult{}, failure
	}
	s.countMuseImage(made.Account)
	data, err := asPNG(made.Data)
	if err != nil {
		return ImageResult{}, &ImageError{Err: fmt.Errorf("Muse returned an unreadable image: %w", err), Status: http.StatusBadGateway, Code: "muse_error", AccountEmail: "muse"}
	}
	stored, err := s.images.Save(ctx, data, r.BaseURL, r.Prompt)
	if err != nil {
		return ImageResult{}, &ImageError{Err: err, Status: 500, Code: "image_save_failed"}
	}
	return ImageResult{B64: base64.StdEncoding.EncodeToString(data), URL: stored.URL, Rel: stored.Rel, Local: stored.Storage != "webdav", RevisedPrompt: defaultString(made.Revised, r.Prompt), Provider: "muse"}, nil
}

// countMuseImage adds one image to the account's count for today; failing to count never fails the image.
func (s *AIService) countMuseImage(account string) {
	if err := s.accounts.repo.AddMuseImage(context.Background(), account, repository.ShanghaiDay(time.Now())); err != nil {
		log.Printf("counting Muse image: %v", err)
	}
}

// MuseStats is what the admin status endpoint reports about Muse beyond the sidecar itself.
func (s *AIService) MuseStats(ctx context.Context) map[string]any {
	stats := map[string]any{"fallback": s.FallbackStats()}
	if counts, err := s.accounts.repo.MuseImages(ctx, repository.ShanghaiDay(time.Now())); err == nil {
		total := 0
		for _, n := range counts {
			total += n
		}
		stats["images_today"] = map[string]any{"total": total, "by_account": counts}
	}
	return stats
}

// fallbackQueue limits ChatGPT-to-Muse image fallbacks: at most FallbackConcurrency run at once and
// at most FallbackQueueSize wait for a slot. Limits are read on every call so settings apply at once.
type fallbackQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	running int
	waiting int
	served  int64
	dropped int64
}

func newFallbackQueue() *fallbackQueue {
	q := &fallbackQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

var errFallbackQueueFull = errors.New("Muse fallback queue is full")

// acquire waits for a slot; it returns errFallbackQueueFull when too many are already waiting,
// or the context error if the caller gives up first.
func (q *fallbackQueue) acquire(ctx context.Context, slots, queueSize int) (func(), error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running >= slots && q.waiting >= queueSize {
		q.dropped++
		return nil, errFallbackQueueFull
	}
	stop := context.AfterFunc(ctx, func() {
		q.mu.Lock()
		q.cond.Broadcast()
		q.mu.Unlock()
	})
	defer stop()
	q.waiting++
	for q.running >= slots && ctx.Err() == nil {
		q.cond.Wait()
	}
	q.waiting--
	if err := ctx.Err(); err != nil {
		q.cond.Broadcast()
		return nil, err
	}
	q.running++
	q.served++
	return func() {
		q.mu.Lock()
		q.running--
		q.cond.Broadcast()
		q.mu.Unlock()
	}, nil
}

// FallbackStats reports the queue for the admin status endpoint.
func (s *AIService) FallbackStats() map[string]any {
	q := s.fallback
	q.mu.Lock()
	defer q.mu.Unlock()
	settings := s.config.MuseConfig()
	return map[string]any{"enabled": settings.Enabled && settings.ImageFallback, "model": settings.FallbackModel, "running": q.running, "waiting": q.waiting, "served": q.served, "dropped": q.dropped, "concurrency": settings.FallbackConcurrency, "queue_size": settings.FallbackQueueSize}
}

// canFallback reports whether a failed ChatGPT image may be retried on Muse.
func (s *AIService) canFallback(ctx context.Context, r ImageRequest) bool {
	settings := s.config.MuseConfig()
	if !settings.Enabled || !settings.ImageFallback || ctx.Err() != nil {
		return false
	}
	// A pinned account means "only this account"; masks are inpainting, which Muse can't do.
	if PinnedAccount(ctx) != "" || len(r.Masks) > 0 {
		return false
	}
	return true
}

// fallbackImage queues one failed ChatGPT image for Muse. The original error is returned when the
// queue is full, so callers still see why ChatGPT failed.
func (s *AIService) fallbackImage(ctx context.Context, r ImageRequest, index int, cause error, log *CallLog) (ImageResult, error) {
	settings := s.config.MuseConfig()
	log.Add("ChatGPT 生图失败，转交 Muse 兜底", map[string]any{"position": index, "error": cause.Error(), "model": settings.FallbackModel})
	release, err := s.fallback.acquire(ctx, settings.FallbackConcurrency, settings.FallbackQueueSize)
	if err != nil {
		log.Add("Muse 兜底未执行", map[string]any{"position": index, "error": err.Error()})
		return ImageResult{}, cause
	}
	defer release()
	result, err := s.museImage(ctx, r, settings.FallbackModel)
	if err != nil {
		log.Add("Muse 兜底失败", map[string]any{"position": index, "error": err.Error()})
		return ImageResult{}, fmt.Errorf("%w (Muse fallback also failed: %v)", cause, err)
	}
	log.Add("Muse 兜底成功", map[string]any{"position": index, "url": result.URL})
	return result, nil
}

// asPNG re-encodes Muse output (WebP or JPEG) as PNG: the gallery stores every image as .png
// and serves it as image/png, so the bytes have to match. PNG input is returned unchanged.
func asPNG(data []byte) ([]byte, error) {
	if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return data, nil
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err = png.Encode(&out, decoded); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
