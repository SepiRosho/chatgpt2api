package muse

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/basketikun/chatgpt2api/internal/config"
)

func TestClient(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("wrong credentials")
		}
		switch r.URL.Path {
		case "/v1/models":
			calls.Add(1)
			fmt.Fprint(w, `{"data":[{"id":"alias-image"}]}`)
		case "/v1/images/edits":
			if err := r.ParseMultipartForm(1024); err != nil || len(r.MultipartForm.File["image"]) != 2 || r.FormValue("response_format") != "b64_json" {
				t.Error("invalid edit form")
			}
			fmt.Fprint(w, `{"data":[{"b64_json":"YWJj","revised_prompt":"edited"}]}`)
		case "/admin/accounts":
			w.WriteHeader(401)
			fmt.Fprint(w, `{"detail":"bad key"}`)
		case "/v1/videos":
			w.WriteHeader(422)
			fmt.Fprint(w, `{"detail":{"message":"bad video"}}`)
		default:
			io.WriteString(w, "unexpected")
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	cfg := &config.Config{Muse: config.MuseSettings{Enabled: true, BaseURL: server.URL, APIKey: "secret"}}
	client := NewClient(cfg)
	ctx := t.Context()
	for range 2 {
		if _, err := client.Models(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 || !client.IsImageModel("alias-image") || !client.IsVideoModel("MuSe-Video") || client.IsMuseModel("gpt-image") {
		t.Fatal("model cache or routing")
	}
	data, prompt, err := client.GenerateImage(ctx, ImageCall{Images: [][]byte{[]byte("one"), []byte("two")}})
	if err != nil || string(data) != "abc" || prompt != "edited" {
		t.Fatal(string(data), prompt, err)
	}
	var e *Error
	if _, err = client.Accounts(ctx); !errors.As(err, &e) || e.Status != 401 || e.Message != "bad key" {
		t.Fatal(err)
	}
	if _, err = client.CreateVideo(ctx, nil); !errors.As(err, &e) || e.Status != 422 || e.Message != `{"message":"bad video"}` {
		t.Fatal(err)
	}
	cfg.Muse.Enabled = false
	if client.Enabled() {
		t.Fatal("stale config")
	}
}
