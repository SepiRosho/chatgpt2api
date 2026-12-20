package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

const maxActiveTasks = 10

// idempotencyWindow is how long an Idempotency-Key keeps pointing at its task.
const idempotencyWindow = 24 * time.Hour

var ErrTooManyTasks = errors.New("è؟›è،Œن¸­çڑ„ن»»هٹ،ه¤ھه¤ڑن؛†ï¼Œè¯·ç­‰ن¸€éƒ¨هˆ†ه®Œوˆگهگژه†چوڈگن؛¤")

// ErrInvalidCallbackURL is returned when callback_url is not an absolute http(s) URL.
var ErrInvalidCallbackURL = errors.New("callback_url must be an absolute http or https URL")

// ErrCallbackNotAllowed is returned when callback_url's host is not in the webhook allowlist.
var ErrCallbackNotAllowed = errors.New("callback_url host is not in the allowed webhook hosts (Settings > API & webhooks)")

// ErrIdempotencyMismatch is returned when an Idempotency-Key is reused for a different request.
var ErrIdempotencyMismatch = errors.New("Idempotency-Key was already used for a different request in the last 24 hours")

// LimitError reports that a per-key limit was reached.
type LimitError struct {
	Code    string // daily_image_limit_exceeded or concurrency_limit_exceeded
	Message string
}

func (e *LimitError) Error() string { return e.Message }

// Webhook delivery: first attempt immediately, then retries after these delays.
var webhookRetryDelays = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute}

type TaskService struct {
	repo    *repository.Repository
	ai      *AIService
	config  *config.Config
	webhook *http.Client

	// submitMu serializes the limit/idempotency checks with task creation, so two
	// simultaneous requests can't both pass a limit or both create a task for one key.
	submitMu sync.Mutex
	// waiters receive the outcome of a running task; see subscribe/publish.
	waitMu  sync.Mutex
	waiters map[int64][]chan TaskOutcome
}

// TaskOptions describes how a task was submitted.
type TaskOptions struct {
	// Endpoint and Summary label the call log; defaults describe the panel's /api/tasks routes.
	Endpoint string
	Summary  string
	// CallbackURL receives a signed POST with the task when it finishes.
	CallbackURL string
	// IdempotencyKey makes retries of the same request return the original task.
	IdempotencyKey string
	// PinnedEmail runs the task on this account only (taken from the request context when empty).
	PinnedEmail string
	// Unlimited skips the default active-task limit (used for synchronous /v1 calls,
	// which were never limited before they ran as tasks). Per-key limits still apply.
	Unlimited bool
}

// Submission is the result of SubmitImage.
type Submission struct {
	Task repository.Task
	// Done receives the outcome exactly once.
	Done <-chan TaskOutcome
	// Replayed is true when an Idempotency-Key matched an earlier task.
	Replayed bool
}

// TaskOutcome is delivered once when a task finishes. Results from a live run carry
// base64 data; results rebuilt from storage (replays) don't, see ImageBase64.
type TaskOutcome struct {
	Task    repository.Task
	Results []ImageResult
	Err     error
}

func NewTaskService(repo *repository.Repository, ai *AIService, config *config.Config) *TaskService {
	client := &http.Client{
		Timeout: 15 * time.Second,
		// Never follow redirects: an allowed host could otherwise forward the webhook anywhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &TaskService{repo: repo, ai: ai, config: config, webhook: client, waiters: map[int64][]chan TaskOutcome{}}
}

func (s *TaskService) List(ctx context.Context, ownerID string, ids []int64, types []string) ([]repository.Task, []int64, error) {
	if err := s.CleanupExpired(ctx); err != nil {
		return nil, nil, err
	}
	items, err := s.repo.Tasks(ctx, ownerID, ids, types)
	if err != nil {
		return nil, nil, err
	}
	found := map[int64]bool{}
	for _, item := range items {
		found[item.ID] = true
	}
	missing := []int64{}
	for _, id := range ids {
		if !found[id] {
			missing = append(missing, id)
		}
	}
	return items, missing, nil
}

// ImagesUsed24h is the number of images the owner requested in the last 24 hours (failures excluded).
func (s *TaskService) ImagesUsed24h(ctx context.Context, ownerID string) (int64, error) {
	return s.repo.ImagesRequestedSince(ctx, ownerID, time.Now().UTC().Add(-24*time.Hour))
}

// ValidateCallbackURL accepts an empty value or an absolute http(s) URL.
func ValidateCallbackURL(value string) error {
	if value == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ErrInvalidCallbackURL
	}
	return nil
}

// CallbackAllowed checks callback_url against the webhook allowlist. Patterns: exact host,
// "*.example.com" (subdomains only), an IP, or a CIDR range (matched against IP literals;
// hostnames are not resolved). An empty allowlist allows every host.
func CallbackAllowed(allowed []string, value string) error {
	if value == "" {
		return nil
	}
	if err := ValidateCallbackURL(value); err != nil {
		return err
	}
	patterns := make([]string, 0, len(allowed))
	for _, pattern := range allowed {
		if pattern = strings.ToLower(strings.TrimSpace(pattern)); pattern != "" {
			patterns = append(patterns, pattern)
		}
	}
	if len(patterns) == 0 {
		return nil
	}
	parsed, _ := url.Parse(value)
	host := strings.ToLower(parsed.Hostname())
	ip := net.ParseIP(host)
	for _, pattern := range patterns {
		switch {
		case strings.Contains(pattern, "/"):
			if _, network, err := net.ParseCIDR(pattern); err == nil && ip != nil && network.Contains(ip) {
				return nil
			}
		case strings.HasPrefix(pattern, "*."):
			if strings.HasSuffix(host, pattern[1:]) && host != pattern[2:] {
				return nil
			}
		case host == pattern:
			return nil
		case ip != nil && net.ParseIP(pattern) != nil && net.ParseIP(pattern).Equal(ip):
			return nil
		}
	}
	return ErrCallbackNotAllowed
}

// SubmitImage stores a task and runs it in the background, independent of the caller's
// connection. With an Idempotency-Key that matches a task from the last 24 hours, it
// returns that task instead of starting a new one.
func (s *TaskService) SubmitImage(ctx context.Context, identity Identity, request ImageRequest, historyID *int64, turnID *int64, kind string, options TaskOptions) (Submission, error) {
	if request.Model == "" || request.Model == "auto" {
		request.Model = s.config.ImageModelName
	}
	if options.PinnedEmail == "" {
		options.PinnedEmail = PinnedAccount(ctx)
	}
	if s.config.BaseURL != "" {
		request.BaseURL = s.config.BaseURL
	}
	taskTitle := title(request.Prompt)
	if historyID != nil {
		if history, err := s.repo.Task(ctx, identity.ID, *historyID); err == nil {
			taskTitle = history.Title
		}
	}
	now := time.Now().UTC()
	item := repository.Task{OwnerID: identity.ID, HistoryID: historyID, TurnID: turnID, Title: taskTitle, Type: kind, Status: "queued", Prompt: request.Prompt, Model: request.Model, Size: request.Size, Quality: request.Quality, OutputCount: request.Count, BaseURL: request.BaseURL, CallbackURL: options.CallbackURL, CreatedAt: now, UpdatedAt: now}
	submission, err := s.enqueue(ctx, identity, item, options)
	if err != nil {
		return Submission{}, err
	}
	submission.Done = s.subscribe(submission.Task)
	if !submission.Replayed {
		go s.runImage(identity, submission.Task, request, options)
	}
	return submission, nil
}

// enqueue serializes idempotency, quota checks and creation for both media types.
func (s *TaskService) enqueue(ctx context.Context, identity Identity, item repository.Task, options TaskOptions) (Submission, error) {
	if err := CallbackAllowed(s.config.WebhookAllowedHosts, options.CallbackURL); err != nil {
		return Submission{}, err
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if options.IdempotencyKey != "" {
		existing, err := s.repo.TaskByIdempotencyKey(ctx, identity.ID, options.IdempotencyKey)
		switch {
		case err == nil && time.Since(existing.CreatedAt) < idempotencyWindow:
			if existing.Type != item.Type || existing.Prompt != item.Prompt {
				return Submission{}, ErrIdempotencyMismatch
			}
			return Submission{Task: existing, Replayed: true}, nil
		case err == nil:
			if err := s.repo.ReleaseIdempotencyKey(ctx, existing.ID); err != nil {
				return Submission{}, err
			}
		case !errors.Is(err, repository.ErrNotFound):
			return Submission{}, err
		}
	}
	if err := s.checkLimits(ctx, identity, item, options); err != nil {
		return Submission{}, err
	}
	if options.IdempotencyKey != "" {
		key := options.IdempotencyKey
		item.IdempotencyKey = &key
	}
	item, err := s.repo.SaveTask(ctx, item)
	if err != nil {
		return Submission{}, err
	}
	if item.HistoryID == nil {
		item.HistoryID = &item.ID
	}
	if item.TurnID == nil {
		item.TurnID = &item.ID
	}
	item, err = s.repo.SaveTask(ctx, item)
	if err != nil {
		return Submission{}, err
	}
	return Submission{Task: item}, nil
}

// checkLimits enforces the per-key concurrency cap and daily quota (admin is never limited),
// and the default active-task limit for async requests. Callers hold submitMu.
func (s *TaskService) checkLimits(ctx context.Context, identity Identity, item repository.Task, options TaskOptions) error {
	if identity.MaxConcurrent > 0 || !options.Unlimited {
		active, err := s.repo.CountActiveTasks(ctx, identity.ID)
		if err != nil {
			return err
		}
		if identity.MaxConcurrent > 0 && active >= int64(identity.MaxConcurrent) {
			return &LimitError{Code: "concurrency_limit_exceeded", Message: fmt.Sprintf("This key allows %s at a time and %d in progress. Wait for one to finish.", countNoun(int64(identity.MaxConcurrent), "job", "jobs"), active)}
		}
		if identity.MaxConcurrent == 0 && !options.Unlimited && active >= maxActiveTasks {
			return ErrTooManyTasks
		}
	}
	if item.Type != VideoGeneration && identity.DailyImageLimit > 0 {
		used, err := s.ImagesUsed24h(ctx, identity.ID)
		if err != nil {
			return err
		}
		if used+int64(item.OutputCount) > int64(identity.DailyImageLimit) {
			return &LimitError{Code: "daily_image_limit_exceeded", Message: fmt.Sprintf("This key allows %s per 24 hours; %d used, %d requested.", countNoun(int64(identity.DailyImageLimit), "image", "images"), used, item.OutputCount)}
		}
	}
	return nil
}

func countNoun(count int64, one string, many string) string {
	if count == 1 {
		return "1 " + one
	}
	return strconv.FormatInt(count, 10) + " " + many
}

// subscribe returns a channel that receives the task's outcome once, whether it is still
// running or already finished.
func (s *TaskService) subscribe(task repository.Task) <-chan TaskOutcome {
	ch := make(chan TaskOutcome, 1)
	s.waitMu.Lock()
	s.waiters[task.ID] = append(s.waiters[task.ID], ch)
	s.waitMu.Unlock()
	// The task may have finished before we subscribed (replays): answer from storage.
	if stored, err := s.repo.Task(context.Background(), task.OwnerID, task.ID); err == nil && (stored.Status == "success" || stored.Status == "error") {
		s.publish(storedOutcome(stored))
	}
	return ch
}

// publish delivers an outcome to everyone waiting on the task.
func (s *TaskService) publish(outcome TaskOutcome) {
	s.waitMu.Lock()
	waiters := s.waiters[outcome.Task.ID]
	delete(s.waiters, outcome.Task.ID)
	s.waitMu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- outcome:
		default:
		}
	}
}

// storedOutcome rebuilds an outcome from a finished task in the database.
func storedOutcome(task repository.Task) TaskOutcome {
	if task.Status == "error" {
		return TaskOutcome{Task: task, Err: errors.New(task.Error)}
	}
	results := make([]ImageResult, 0, len(task.Results))
	for _, result := range task.Results {
		results = append(results, ImageResult{URL: result.URL, Rel: result.Path, Local: result.Path != "", RevisedPrompt: result.RevisedPrompt})
	}
	return TaskOutcome{Task: task, Results: results}
}

// ImageBase64 loads a stored image as base64, for replayed responses that ask for b64_json.
func (s *TaskService) ImageBase64(ctx context.Context, result ImageResult) (string, error) {
	if result.B64 != "" {
		return result.B64, nil
	}
	rel := result.Rel
	if rel == "" {
		if index := strings.Index(result.URL, "/images/"); index >= 0 {
			rel = result.URL[index+len("/images/"):]
		}
	}
	data, err := s.ai.images.Bytes(ctx, rel)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

func (s *TaskService) runImage(identity Identity, task repository.Task, request ImageRequest, options TaskOptions) {
	// Detached from the request so a dropped connection doesn't cancel the job; keeps the pin.
	ctx := WithPinnedAccount(context.Background(), options.PinnedEmail)
	now := time.Now().UTC()
	task.Status, task.Progress, task.StartedAt, task.UpdatedAt = "running", "", &now, now
	s.repo.SaveTask(ctx, task)
	started := time.Now()
	endpoint := options.Endpoint
	if endpoint == "" {
		endpoint = map[string]string{"image_generation": "/api/tasks/image-generation", "image_edit": "/api/tasks/image-edit"}[task.Type]
	}
	summary := options.Summary
	if summary == "" {
		summary = task.Type + " "
	}
	callLog := s.ai.logs.NewCallLog(identity, endpoint, task.Model, summary, task.Prompt, started)
	results, err := s.ai.Images(ctx, request, callLog)
	ended := time.Now().UTC()
	duration := int(time.Since(started).Milliseconds())
	task.EndedAt, task.UpdatedAt, task.DurationMS = &ended, ended, &duration
	if err != nil {
		var imageErr *ImageError
		if errors.As(err, &imageErr) {
			task.ConversationID = imageErr.ConversationID
			task.AccountEmail = imageErr.AccountEmail
		}
		task.Status, task.Error, task.Progress = "error", err.Error(), ""
		s.repo.SaveTask(ctx, task)
	} else {
		output := make([]repository.TaskResult, 0, len(results))
		for index, result := range results {
			output = append(output, repository.TaskResult{TaskID: task.ID, Position: index, Type: "image", Name: "image-" + strconv.Itoa(index+1) + ".png", URL: result.URL, Path: localRel(result), RevisedPrompt: result.RevisedPrompt, ContentType: "image/png"})
		}
		s.repo.ReplaceTaskResults(ctx, task.ID, output)
		task.InputTokens, task.OutputTokens, task.TotalTokens = imageTaskUsage(request, results)
		task.Status, task.Progress = "success", ""
		s.repo.SaveTask(ctx, task)
	}
	if stored, loadErr := s.repo.Task(ctx, task.OwnerID, task.ID); loadErr == nil {
		task = stored
	}
	s.publish(TaskOutcome{Task: task, Results: results, Err: err})
	if task.CallbackURL != "" {
		s.deliverWebhook(identity, task)
	}
}

// localRel returns the result's relative path when the file is on this server's disk.
func localRel(result ImageResult) string {
	if !result.Local {
		return ""
	}
	return result.Rel
}

// ResolveAccountPin lets task handlers validate a requested pool account ID.
func (s *TaskService) ResolveAccountPin(ctx context.Context, identity Identity, id int64) (string, error) {
	return s.ai.ResolveAccountPin(ctx, identity, id)
}

// LocalPath resolves an image path relative to data/images to an absolute path on disk,
// or "" when the file is not stored locally.
func (s *TaskService) LocalPath(rel string) string {
	if rel == "" {
		return ""
	}
	path, err := s.ai.images.LocalPath(rel)
	if err != nil {
		return ""
	}
	return path
}

// TaskPayload is the public JSON shape of a task, shared by /api/tasks and webhooks.
func (s *TaskService) TaskPayload(item repository.Task, localPaths bool) map[string]any {
	results := make([]map[string]any, 0, len(item.Results))
	for _, result := range item.Results {
		entry := map[string]any{"position": result.Position, "type": result.Type, "name": result.Name, "url": result.URL, "revised_prompt": result.RevisedPrompt, "content_type": result.ContentType, "size": result.Size}
		if localPaths {
			if result.Type == "video" {
				entry["local_path"] = VideoPath(result.Path)
			} else {
				entry["local_path"] = s.LocalPath(result.Path)
			}
		}
		results = append(results, entry)
	}
	idempotencyKey := ""
	if item.IdempotencyKey != nil {
		idempotencyKey = *item.IdempotencyKey
	}
	return map[string]any{"id": item.ID, "title": item.Title, "history_id": item.HistoryID, "turn_id": item.TurnID, "type": item.Type, "status": item.Status, "prompt": item.Prompt, "prompt_deleted": item.PromptDeleted, "results_deleted": item.ResultsDeleted, "model": item.Model, "size": item.Size, "quality": item.Quality, "output_count": item.OutputCount, "error": item.Error, "progress": item.Progress, "duration_ms": item.DurationMS, "input_tokens": item.InputTokens, "output_tokens": item.OutputTokens, "total_tokens": item.TotalTokens, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt, "started_at": item.StartedAt, "ended_at": item.EndedAt, "elapsed_seconds": item.ElapsedSeconds(), "callback_url": item.CallbackURL, "callback_status": item.CallbackStatus, "idempotency_key": idempotencyKey, "results": results}
}

// WebhookSignature signs "timestamp.body" with HMAC-SHA256 keyed by the caller's API key.
func WebhookSignature(secret string, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// deliverWebhook POSTs the finished task to its callback URL, retrying non-2xx responses
// and network errors, and records the outcome in callback_status. The allowlist is checked
// again here because it may have changed since the task was submitted.
func (s *TaskService) deliverWebhook(identity Identity, task repository.Task) {
	if err := CallbackAllowed(s.config.WebhookAllowedHosts, task.CallbackURL); err != nil {
		s.repo.UpdateTaskCallback(context.Background(), task.ID, "blocked: host not in allowed webhook hosts")
		return
	}
	media := "image"
	if task.Type == VideoGeneration {
		media = "video"
	}
	event := media + ".task.succeeded"
	if task.Status != "success" {
		event = media + ".task.failed"
	}
	body, _ := json.Marshal(map[string]any{"event": event, "task": s.TaskPayload(task, identity.LocalPaths)})
	status := ""
	for attempt := 0; attempt <= len(webhookRetryDelays); attempt++ {
		if attempt > 0 {
			time.Sleep(webhookRetryDelays[attempt-1])
		}
		status = s.postWebhook(identity.Secret, task, event, body, attempt+1)
		if status == "delivered" {
			break
		}
	}
	s.repo.UpdateTaskCallback(context.Background(), task.ID, status)
}

func (s *TaskService) postWebhook(secret string, task repository.Task, event string, body []byte, attempt int) string {
	req, err := http.NewRequest(http.MethodPost, task.CallbackURL, bytes.NewReader(body))
	if err != nil {
		return "failed: " + err.Error()
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ChatGPT2API-Webhook/"+s.config.Version)
	req.Header.Set("X-ChatGPT2API-Event", event)
	req.Header.Set("X-ChatGPT2API-Task-Id", strconv.FormatInt(task.ID, 10))
	req.Header.Set("X-ChatGPT2API-Delivery-Attempt", strconv.Itoa(attempt))
	req.Header.Set("X-ChatGPT2API-Timestamp", timestamp)
	req.Header.Set("X-ChatGPT2API-Signature", WebhookSignature(secret, timestamp, body))
	response, err := s.webhook.Do(req)
	if err != nil {
		return "failed: " + truncate(err.Error(), 200)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Sprintf("failed: HTTP %d", response.StatusCode)
	}
	return "delivered"
}

func truncate(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		return value[:limit]
	}
	return value
}

func (s *TaskService) CleanupExpired(ctx context.Context) error {
	return s.repo.DeleteFinishedTasksBefore(ctx, time.Now().AddDate(0, 0, -s.config.Image.RetentionDays))
}
func title(value string) string {
	runes := []rune(value)
	if len(runes) > 24 {
		return string(runes[:24])
	}
	return value
}
