package muse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
)

func taskClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	poll, retry := imagePollInterval, imageQueueRetry
	imagePollInterval, imageQueueRetry = time.Millisecond, time.Millisecond
	t.Cleanup(func() { imagePollInterval, imageQueueRetry = poll, retry })
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return NewClient(&config.Config{Muse: config.MuseSettings{Enabled: true, BaseURL: server.URL, APIKey: "k"}})
}

func TestImageTaskReportsAccountAndCleansUp(t *testing.T) {
	var submits, polls, deletes atomic.Int32
	client := taskClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/images/generations":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			if body["async"] != true || body["response_format"] != "b64_json" {
				t.Errorf("submit body %v", body)
			}
			if submits.Add(1) == 1 { // full queue: must wait and resubmit
				w.WriteHeader(429)
				fmt.Fprint(w, `{"detail":"Image queue is full; retry later"}`)
				return
			}
			w.WriteHeader(202)
			fmt.Fprint(w, `{"task_id":"task_1","status":"queued"}`)
		case "GET /v1/images/tasks/task_1":
			switch polls.Add(1) {
			case 1:
				w.WriteHeader(502) // one failed poll is tolerated
			case 2:
				fmt.Fprint(w, `{"status":"processing","account":"acc1"}`)
			default:
				fmt.Fprint(w, `{"status":"completed","account":"acc1","data":[{"b64_json":"YWJj","revised_prompt":"fox"}]}`)
			}
		case "DELETE /admin/tasks/task_1":
			deletes.Add(1)
		default:
			t.Error(r.Method, r.URL.Path)
		}
	})
	img, err := client.GenerateImage(t.Context(), ImageCall{Prompt: "fox", Model: "muse-image-2.0"})
	if err != nil || string(img.Data) != "abc" || img.Account != "acc1" || img.Revised != "fox" {
		t.Fatalf("%+v %v", img, err)
	}
	if submits.Load() != 2 || deletes.Load() != 1 {
		t.Fatalf("submits %d deletes %d", submits.Load(), deletes.Load())
	}
}

func TestImageTaskFailureAndDeadline(t *testing.T) {
	status := `{"status":"failed","error":"额度不足","account":"acc1"}`
	client := taskClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			if !strings.Contains(r.Header.Get("Content-Type"), "multipart/") || r.FormValue("async") != "true" {
				t.Error("edits must be submitted as async multipart")
			}
			fmt.Fprint(w, `{"task_id":"task_1"}`)
			return
		}
		fmt.Fprint(w, status)
	})
	call := ImageCall{Prompt: "fox", Images: [][]byte{{1}}}
	var e *Error
	if _, err := client.GenerateImage(t.Context(), call); !errors.As(err, &e) || e.Status != 502 || e.Message != "额度不足" {
		t.Fatalf("failure = %v", err)
	}
	status = `{"status":"processing"}`
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := client.GenerateImage(ctx, call); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stuck task = %v, want deadline exceeded", err)
	}
}
