package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

const VideoGeneration = "video_generation"

var videoRel = regexp.MustCompile(`^[0-9]{4}/[0-9]{2}/[0-9]{2}/[A-Z2-7]+\.mp4$`)

func VideoPath(rel string) string {
	if !videoRel.MatchString(rel) {
		return ""
	}
	path, err := filepath.Abs(filepath.Join("data", "videos", rel))
	if err != nil {
		return ""
	}
	return path
}

func OpenVideo(rel string) (*os.File, error) {
	if !videoRel.MatchString(rel) {
		return nil, os.ErrNotExist
	}
	return os.OpenInRoot(filepath.Join("data", "videos"), filepath.FromSlash(rel))
}

func (s *TaskService) VideoTask(ctx context.Context, owner string, id int64) (repository.Task, error) {
	task, err := s.repo.Task(ctx, owner, id)
	if err == nil && task.Type != VideoGeneration {
		return repository.Task{}, repository.ErrNotFound
	}
	return task, err
}

func (s *TaskService) SubmitVideo(ctx context.Context, caller Identity, body map[string]any, baseURL string, timeout time.Duration, options TaskOptions) (Submission, error) {
	prompt, _ := body["prompt"].(string)
	model, _ := body["model"].(string)
	size, _ := body["size"].(string)
	now := time.Now().UTC()
	item := repository.Task{OwnerID: caller.ID, Title: title(prompt), Type: VideoGeneration, Status: "queued", Prompt: prompt, Model: model, Size: size, OutputCount: 1, BaseURL: defaultString(s.config.BaseURL, baseURL), CallbackURL: options.CallbackURL, CreatedAt: now, UpdatedAt: now}
	sub, err := s.enqueue(ctx, caller, item, options)
	if err == nil && !sub.Replayed {
		go s.runVideo(caller, sub.Task, body, timeout)
	}
	return sub, err
}

func (s *TaskService) runVideo(caller Identity, task repository.Task, body map[string]any, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	start := time.Now().UTC()
	task.StartedAt, task.UpdatedAt, task.Status = &start, start, "running"
	result, err := s.generateVideo(ctx, &task, body)
	cancel()
	// Persist terminal state even if the sidecar deadline expired.
	ctx = context.Background()
	if err == nil {
		err = s.repo.ReplaceTaskResults(ctx, task.ID, []repository.TaskResult{result})
		if err == nil {
			task.Results = []repository.TaskResult{result}
		} else {
			os.Remove(VideoPath(result.Path))
		}
	}
	end := time.Now().UTC()
	ms := int(end.Sub(start).Milliseconds())
	task.EndedAt, task.UpdatedAt, task.DurationMS = &end, end, &ms
	if err != nil {
		task.Status, task.Error = "error", err.Error()
	} else {
		task.Status, task.Progress = "success", "100"
	}
	if _, err = s.repo.SaveTask(ctx, task); err != nil {
		log.Printf("saving video task %d: %v", task.ID, err)
		return
	}
	if task.CallbackURL != "" {
		s.deliverWebhook(caller, task)
	}
}

func (s *TaskService) generateVideo(ctx context.Context, task *repository.Task, body map[string]any) (repository.TaskResult, error) {
	var empty repository.TaskResult
	if _, err := s.repo.SaveTask(ctx, *task); err != nil {
		return empty, err
	}
	client := s.ai.Muse
	id, err := client.CreateVideo(ctx, body)
	if err != nil {
		return empty, err
	}
	task.ConversationID = id
	if _, err = s.repo.SaveTask(ctx, *task); err != nil {
		return empty, err
	}
	for {
		state, err := client.Video(ctx, id)
		if err != nil {
			return empty, err
		}
		if n, ok := state["progress"].(float64); ok {
			task.Progress = strconv.Itoa(min(99, max(0, int(n))))
		}
		switch state["status"] {
		case "completed":
			return s.downloadVideo(ctx, *task)
		case "failed":
			if detail, ok := state["error"].(map[string]any); ok && detail["message"] != nil {
				return empty, fmt.Errorf("%v", detail["message"])
			}
			if msg := state["error"]; msg != nil {
				return empty, fmt.Errorf("%v", msg)
			}
			return empty, errors.New("Muse video generation failed")
		case "queued", "processing":
			task.UpdatedAt = time.Now().UTC()
			if _, err = s.repo.SaveTask(ctx, *task); err != nil {
				return empty, err
			}
		default:
			return empty, errors.New("unexpected Muse video status")
		}
		select {
		case <-ctx.Done():
			return empty, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func (s *TaskService) downloadVideo(ctx context.Context, task repository.Task) (repository.TaskResult, error) {
	var empty repository.TaskResult
	stream, _, err := s.ai.Muse.VideoContent(ctx, task.ConversationID)
	if err != nil {
		return empty, err
	}
	defer stream.Close()
	rel := time.Now().Format("2006/01/02/") + rand.Text() + ".mp4"
	path := VideoPath(rel)
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return empty, err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".video-*")
	if err != nil {
		return empty, err
	}
	defer os.Remove(file.Name())
	size, err := io.Copy(file, stream)
	closeErr := file.Close()
	if err != nil {
		return empty, err
	}
	if closeErr != nil {
		return empty, closeErr
	}
	if size == 0 {
		return empty, errors.New("empty Muse video")
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return empty, err
	}
	return repository.TaskResult{TaskID: task.ID, Type: "video", Name: "video.mp4", URL: strings.TrimRight(task.BaseURL, "/") + "/videos/" + rel, Path: rel, ContentType: "video/mp4", Size: size}, nil
}
