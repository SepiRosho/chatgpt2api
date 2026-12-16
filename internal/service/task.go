package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

const maxActiveTasks = 10

var ErrTooManyTasks = errors.New("进行中的任务太多了，请等一部分完成后再提交")

// ErrInvalidCallbackURL is returned when callback_url is not an absolute http(s) URL.
var ErrInvalidCallbackURL = errors.New("callback_url must be an absolute http or https URL")

// Webhook delivery: first attempt immediately, then retries after these delays.
var webhookRetryDelays = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute}

type TaskService struct {
	repo    *repository.Repository
	ai      *AIService
	config  *config.Config
	webhook *http.Client
}

// TaskOptions describes how a task was submitted.
type TaskOptions struct {
	// Endpoint and Summary label the call log; defaults describe the panel's /api/tasks routes.
	Endpoint string
	Summary  string
	// CallbackURL receives a signed POST with the task when it finishes.
	CallbackURL string
	// Unlimited skips the per-key active task limit (used for synchronous /v1 calls,
	// which were never limited before they ran as tasks).
	Unlimited bool
}

// TaskOutcome is delivered once when a task finishes. Results carry base64 data,
// which the stored task does not keep.
type TaskOutcome struct {
	Task    repository.Task
	Results []ImageResult
	Err     error
}

func NewTaskService(repo *repository.Repository, ai *AIService, config *config.Config) *TaskService {
	return &TaskService{repo: repo, ai: ai, config: config, webhook: &http.Client{Timeout: 15 * time.Second}}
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

// SubmitImage stores a task and runs it in the background, independent of the caller's
// connection. The returned channel receives the outcome exactly once.
func (s *TaskService) SubmitImage(ctx context.Context, identity Identity, request ImageRequest, historyID *int64, turnID *int64, kind string, options TaskOptions) (repository.Task, <-chan TaskOutcome, error) {
	if request.Model == "" || request.Model == "auto" {
		request.Model = s.config.ImageModelName
	}
	if err := ValidateCallbackURL(options.CallbackURL); err != nil {
		return repository.Task{}, nil, err
	}
	if !options.Unlimited {
		active, err := s.repo.CountActiveTasks(ctx, identity.ID)
		if err != nil {
			return repository.Task{}, nil, err
		}
		if active >= maxActiveTasks {
			return repository.Task{}, nil, ErrTooManyTasks
		}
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
	item, err := s.repo.SaveTask(ctx, item)
	if err != nil {
		return item, nil, err
	}
	if item.HistoryID == nil {
		item.HistoryID = &item.ID
	}
	if item.TurnID == nil {
		item.TurnID = &item.ID
	}
	item, err = s.repo.SaveTask(ctx, item)
	if err != nil {
		return item, nil, err
	}
	done := make(chan TaskOutcome, 1)
	go s.runImage(identity, item, request, options, done)
	return item, done, nil
}

func (s *TaskService) runImage(identity Identity, task repository.Task, request ImageRequest, options TaskOptions, done chan<- TaskOutcome) {
	ctx := context.Background()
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
	done <- TaskOutcome{Task: task, Results: results, Err: err}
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
			entry["local_path"] = s.LocalPath(result.Path)
		}
		results = append(results, entry)
	}
	return map[string]any{"id": item.ID, "title": item.Title, "history_id": item.HistoryID, "turn_id": item.TurnID, "type": item.Type, "status": item.Status, "prompt": item.Prompt, "prompt_deleted": item.PromptDeleted, "results_deleted": item.ResultsDeleted, "model": item.Model, "size": item.Size, "quality": item.Quality, "output_count": item.OutputCount, "error": item.Error, "progress": item.Progress, "duration_ms": item.DurationMS, "input_tokens": item.InputTokens, "output_tokens": item.OutputTokens, "total_tokens": item.TotalTokens, "created_at": item.CreatedAt, "updated_at": item.UpdatedAt, "started_at": item.StartedAt, "ended_at": item.EndedAt, "elapsed_seconds": item.ElapsedSeconds(), "callback_url": item.CallbackURL, "callback_status": item.CallbackStatus, "results": results}
}

// WebhookSignature signs "timestamp.body" with HMAC-SHA256 keyed by the caller's API key.
func WebhookSignature(secret string, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// deliverWebhook POSTs the finished task to its callback URL, retrying non-2xx responses
// and network errors, and records the outcome in callback_status.
func (s *TaskService) deliverWebhook(identity Identity, task repository.Task) {
	event := "image.task.succeeded"
	if task.Status != "success" {
		event = "image.task.failed"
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
