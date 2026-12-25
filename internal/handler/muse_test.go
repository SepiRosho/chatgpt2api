package handler

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

type museGateway struct {
	*gin.Engine
	cfg     *config.Config
	tasks   *service.TaskService
	sidecar *httptest.Server
}

func newMuseGateway(t *testing.T, fake http.HandlerFunc) *museGateway {
	t.Helper()
	t.Chdir(t.TempDir())
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sidecar" {
			t.Error("wrong sidecar auth")
		}
		fake(w, r)
	}))
	t.Cleanup(sidecar.Close)
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	cfg := &config.Config{Muse: config.MuseSettings{Enabled: true, BaseURL: sidecar.URL, APIKey: "sidecar"}, ImageModelName: "gpt-image", Image: config.ImageSettings{RetentionDays: 30}}
	proxy := service.NewProxyService(cfg)
	accounts := service.NewAccountService(repo, proxy)
	catalog := service.NewCatalogService(accounts, proxy, cfg)
	logs := service.NewLogService(repo)
	images := service.NewImageService(repo, cfg)
	ai := service.NewAIService(accounts, catalog, images, logs, proxy, cfg)
	tasks := service.NewTaskService(repo, ai, cfg)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		id := c.GetHeader("User")
		if id == "" {
			id = "owner"
		}
		c.Set("identity", service.Identity{ID: id, Role: id, Secret: "key", MaxConcurrent: 1, DailyImageLimit: 2, LocalPaths: id == "owner" && c.GetHeader("Hide") == ""})
	})
	v1 := engine.Group("/v1", PinAccount(accounts))
	NewAIHandler(ai, logs, nil, images, cfg, tasks).RegisterRoutes(v1)
	NewCatalogHandler(catalog, cfg).RegisterRoutes(v1)
	api := engine.Group("/api")
	NewTaskHandler(tasks, nil, images, cfg).RegisterRoutes(api)
	NewPoolStatusHandler(accounts).RegisterRoutes(api)
	RegisterMuseAdmin(engine.Group("/api", Admin), cfg, ai.Muse, ai.MuseStats)
	RegisterPublicVideos(engine)
	RegisterMuseViewer(engine, cfg, ai.Muse)
	return &museGateway{engine, cfg, tasks, sidecar}
}

func (g *museGateway) call(t *testing.T, status int, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	return w
}
func decodedMuse(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err, w.Body.String())
	}
	return result
}

func TestMuseText(t *testing.T) {
	release := make(chan struct{})
	g := newMuseGateway(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if strings.Contains(string(data), "account_id") || !strings.Contains(string(data), "muse-spark") {
			t.Error(string(data))
		}
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-time.After(4 * time.Second):
				t.Error("stream buffered")
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(422)
			fmt.Fprint(w, r.URL.Path)
		}
	})
	for _, p := range []string{"/v1/responses", "/v1/messages"} {
		w := g.call(t, 422, "POST", p, `{"model":"muse-spark","account_id":null}`)
		if w.Body.String() != p || w.Header().Get("Content-Type") != "application/json" {
			t.Fatal(w.Body.String())
		}
	}
	server := httptest.NewServer(g)
	defer server.Close()
	resp, err := http.Post(server.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"muse-spark","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	line, _ := reader.ReadString('\n')
	close(release)
	rest, _ := io.ReadAll(reader)
	if line != "data: first\n" || string(rest) != "\ndata: [DONE]\n\n" {
		t.Fatal(line, string(rest))
	}
	for _, p := range []string{"/v1/messages", "/v1/images/generations", "/api/tasks/image-generation"} {
		w := g.call(t, 400, "POST", p, `{"model":"muse-image","prompt":"paint","account_id":12}`)
		if !strings.Contains(w.Body.String(), "account_pin_unsupported") {
			t.Fatal(w.Body.String())
		}
	}
	w := g.call(t, 400, "POST", "/v1/responses", `{"model":"muse-spark"}`, "User", "admin", "X-Account-Email", "example@test")
	if !strings.Contains(w.Body.String(), "account_pin_unsupported") {
		t.Fatal(w.Body.String())
	}
	g.cfg.Muse.Enabled = false
	for _, p := range []string{"/v1/chat/completions", "/v1/videos", "/v1/images/generations"} {
		w = g.call(t, 400, "POST", p, `{"model":"muse-image","prompt":"hi"}`)
		if !strings.Contains(w.Body.String(), "muse_disabled") {
			t.Fatal(w.Body.String())
		}
	}
}

func TestMuseImages(t *testing.T) {
	var calls atomic.Int32
	g := newMuseGateway(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path != "/v1/images/generations" || body["response_format"] != "b64_json" {
			t.Error(body)
		}
		fmt.Fprint(w, `{"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC","revised_prompt":"fox"}]}`)
	})
	const path = "/v1/images/generations"
	const body = `{"prompt":"fox","model":"muse-image"}`
	w := g.call(t, 200, "POST", path, body, "Idempotency-Key", "sync")
	data := decodedMuse(t, w)["data"].([]any)[0].(map[string]any)
	if data["b64_json"] != "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC" || !filepath.IsAbs(data["local_path"].(string)) {
		t.Fatal(data)
	}
	w = g.call(t, 200, "POST", path, body, "Idempotency-Key", "sync")
	if w.Header().Get("Idempotent-Replayed") != "true" || !strings.Contains(w.Body.String(), "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC") {
		t.Fatal(w.Body.String())
	}
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-ChatGPT2API-Event") != "image.task.succeeded" {
			t.Error("wrong image event")
		}
	}))
	defer hook.Close()
	async := fmt.Sprintf(`{"prompt":"moon","model":"muse-image","async":true,"callback_url":%q}`, hook.URL)
	w = g.call(t, 202, "POST", path, async, "Idempotency-Key", "async")
	id := w.Header().Get("X-Task-Id")
	w = g.call(t, 202, "POST", path, async, "Idempotency-Key", "async")
	if w.Header().Get("X-Task-Id") != id || w.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatal(w.Body.String())
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		w = g.call(t, 200, "GET", "/api/tasks?ids="+id, "")
		if strings.Contains(w.Body.String(), `"status":"success"`) && strings.Contains(w.Body.String(), `"callback_status":"delivered"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(w.Body.String())
		}
	}
	if calls.Load() != 2 || !strings.Contains(w.Body.String(), "/images/") {
		t.Fatal(w.Body.String())
	}
	g.call(t, 429, "POST", path, body)
}

func TestMuseImageFailures(t *testing.T) {
	g := newMuseGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"detail":"invalid key"}`)
	})
	const path = "/v1/images/generations"
	const body = `{"prompt":"fox","model":"muse-image"}`
	if w := g.call(t, 502, "POST", path, body); !strings.Contains(w.Body.String(), "muse_account_invalid") {
		t.Fatal(w.Body.String())
	}
	g.sidecar.Close()
	if w := g.call(t, 502, "POST", path, body); !strings.Contains(w.Body.String(), "muse_unavailable") {
		t.Fatal(w.Body.String())
	}
	g.call(t, 200, "GET", "/v1/models", "")
}

func TestMuseVideo(t *testing.T) {
	var polls atomic.Int32
	g := newMuseGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/videos":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			if body["model"] != "muse-video-2.0" || body["callback_url"] != nil {
				t.Error(body)
			}
			fmt.Fprintf(w, `{"task_id":%q}`, body["prompt"])
		case "/v1/videos/clip":
			if polls.Add(1) == 1 {
				fmt.Fprint(w, `{"status":"processing","progress":42}`)
				return
			}
			fmt.Fprint(w, `{"status":"completed"}`)
		case "/v1/videos/clip/content":
			fmt.Fprint(w, "mp4-data")
		case "/v1/videos/fail":
			fmt.Fprint(w, `{"status":"failed","error":"quota"}`)
		default:
			t.Error(r.URL.Path)
		}
	})
	events := make(chan string, 2)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if service.WebhookSignature("key", r.Header.Get("X-ChatGPT2API-Timestamp"), data) != r.Header.Get("X-ChatGPT2API-Signature") {
			t.Error("signature")
		}
		events <- r.Header.Get("X-ChatGPT2API-Event")
	}))
	defer hook.Close()
	for _, prompt := range []string{"clip", "fail"} {
		body := fmt.Sprintf(`{"prompt":%q,"callback_url":%q}`, prompt, hook.URL)
		w := g.call(t, 200, "POST", "/v1/videos", body, "Idempotency-Key", prompt)
		result := decodedMuse(t, w)
		if result["status"] != "queued" || result["object"] != "video" {
			t.Fatal(result)
		}
		path := "/v1/videos/" + result["id"].(string)
		if prompt == "clip" {
			replay := g.call(t, 200, "POST", "/v1/videos/generations", body, "Idempotency-Key", prompt)
			if replay.Header().Get("Idempotent-Replayed") != "true" {
				t.Fatal("missing replay")
			}
			g.call(t, 429, "POST", "/v1/images/generations", `{"model":"muse-image","prompt":"fox"}`)
			g.call(t, 404, "GET", path+"/content", "")
		}
		expected := "video.task.succeeded"
		if prompt == "fail" {
			expected = "video.task.failed"
		}
		select {
		case event := <-events:
			if event != expected {
				t.Fatal(event)
			}
		case <-time.After(12 * time.Second):
			t.Fatal("missing webhook")
		}
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			w = g.call(t, 200, "GET", "/api/tasks?ids="+result["id"].(string), "")
			if strings.Contains(w.Body.String(), "delivered") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal(w.Body.String())
			}
		}
		status := decodedMuse(t, g.call(t, 200, "GET", path, ""))
		if prompt == "fail" {
			if status["status"] != "failed" || status["error"].(map[string]any)["message"] != "quota" {
				t.Fatal(status)
			}
			continue
		}
		if status["status"] != "completed" || status["progress"] != float64(100) {
			t.Fatal(status)
		}
		if _, err := os.Stat(status["local_path"].(string)); err != nil {
			t.Fatal(err)
		}
		if decodedMuse(t, g.call(t, 200, "GET", path, "", "Hide", "true"))["local_path"] != nil {
			t.Fatal("path disclosed")
		}
		for _, p := range []string{path + "/content", strings.TrimPrefix(status["url"].(string), "http://example.com")} {
			if got := g.call(t, 200, "GET", p, "").Body.String(); got != "mp4-data" {
				t.Fatal(got)
			}
		}
		g.call(t, 404, "GET", path, "", "User", "other")
		g.call(t, 404, "GET", path+"/content", "", "User", "other")
		g.call(t, 404, "GET", "/videos/../config.yaml", "")
		if used, err := g.tasks.ImagesUsed24h(t.Context(), "owner"); err != nil || used != 0 {
			t.Fatal(used, err)
		}
	}
}

func TestMuseAdminPoolModels(t *testing.T) {
	g := newMuseGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/accounts":
			fmt.Fprint(w, `{"accounts":[{"id":"a","label":"private","note":"note","proxy":"secret"},{"enabled":false,"ok":false},{"ok":false},{"video_cooldown_until":4200000000}]}`)
		case "/admin/accounts/a":
			data, _ := io.ReadAll(r.Body)
			if r.Method != "PATCH" || r.URL.RawQuery != "x=1" || string(data) != "{}" || r.Header.Get("Content-Type") != "application/json" {
				t.Error("wrong proxy request")
			}
			w.WriteHeader(409)
			fmt.Fprint(w, "conflict")
		case "/admin/update/check":
			fmt.Fprint(w, "ok")
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"other"},{"id":"other"}]}`)
		default:
			t.Error(r.URL.Path)
		}
	})
	admin := []string{"User", "admin"}
	g.call(t, 403, "GET", "/api/muse/status", "")
	if decodedMuse(t, g.call(t, 200, "GET", "/api/muse/status", "", admin...))["accounts"] != float64(4) {
		t.Fatal("accounts")
	}
	base := "/api/muse/admin/"
	for _, path := range []string{"accounts/../status", "accounts/%2e%2e/status", "update/run", "other", "accounts2"} {
		g.call(t, 404, "GET", base+path, "", admin...)
	}
	g.call(t, 404, "POST", base+"update/check", "", admin...)
	g.call(t, 200, "GET", base+"update/check", "", admin...)
	if w := g.call(t, 409, "PATCH", base+"accounts/a?x=1", "{}", admin...); w.Body.String() != "conflict" {
		t.Fatal(w.Body.String())
	}
	pool := "/api/pool/status"
	w := g.call(t, 200, "GET", pool, "")
	counts := decodedMuse(t, w)["muse"].(map[string]any)["counts"].(map[string]any)
	for _, key := range []string{"active", "disabled", "invalid", "cooling_down"} {
		if counts[key] != float64(1) {
			t.Fatal(counts)
		}
	}
	if strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "note") {
		t.Fatal("private fields")
	}
	w = g.call(t, 200, "GET", pool, "", admin...)
	if !strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "secret") {
		t.Fatal(w.Body.String())
	}
	w = g.call(t, 200, "GET", "/v1/models", "")
	if strings.Count(w.Body.String(), `"owned_by":"muse"`) != 1 {
		t.Fatal(w.Body.String())
	}
	g.sidecar.Close()
	if !strings.Contains(g.call(t, 200, "GET", pool, "").Body.String(), `"reachable":false`) {
		t.Fatal("outage")
	}
	g.call(t, 502, "GET", base+"status", "", admin...)
	g.cfg.Muse.Enabled = false
	g.call(t, 400, "GET", base+"status", "", admin...)
	if decodedMuse(t, g.call(t, 200, "GET", pool, ""))["muse"] != nil {
		t.Fatal("disabled Muse")
	}
}

// A 401 from czg (expired Muse session or wrong sidecar key) must not reach the panel as 401,
// which would sign the admin out.
func TestMuseUpstreamUnauthorizedBecomes502(t *testing.T) {
	g := newMuseGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(401)
		fmt.Fprint(w, `{"detail":"session expired"}`)
	})
	admin := []string{"User", "admin"}
	w := g.call(t, 502, "POST", "/api/muse/admin/accounts/a/quota", "", admin...)
	if body := decodedMuse(t, w); body["error"].(map[string]any)["message"] != "session expired" {
		t.Fatal(w.Body.String())
	}
	g.call(t, 502, "POST", "/v1/chat/completions", `{"model":"muse-spark","messages":[{"role":"user","content":"hi"}]}`)
}

func TestMuseSidecarAdminAllowlist(t *testing.T) {
	var seen []string
	g := newMuseGateway(t, func(w http.ResponseWriter, r *http.Request) { seen = append(seen, r.URL.Path); fmt.Fprint(w, "{}") })
	admin := []string{"User", "admin"}
	for _, p := range []string{"guard", "runtime-settings", "proxies", "proxies/test-all", "guided-login/start", "accounts/a/reset-vm"} {
		g.call(t, 200, "POST", "/api/muse/admin/"+p, "{}", admin...)
		g.call(t, 403, "POST", "/api/muse/admin/"+p, "{}")
	}
	allowed := len(seen)
	for _, p := range []string{"apikey", "apikey/rotate", "auth/setup", "repo/push", "tunnel/start", "cli-tools", "auto-import/start", "update/upgrade", "proxies/../apikey"} {
		g.call(t, 404, "POST", "/api/muse/admin/"+p, "{}", admin...)
	}
	if len(seen) != allowed {
		t.Fatalf("blocked paths reached the sidecar: %v", seen[allowed:])
	}
}

func TestMuseViewerNeedsTokenAndHidesCredentials(t *testing.T) {
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("panel credentials reached the sidecar")
		}
		if r.URL.Query().Get("token") == "html" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<html><head></head><body>view</body></html>")
			return
		}
		fmt.Fprint(w, r.URL.Path+"?"+r.URL.RawQuery)
	}))
	defer sidecar.Close()
	g := newMuseGateway(t, func(http.ResponseWriter, *http.Request) {})
	g.cfg.Muse.BaseURL = sidecar.URL
	front := httptest.NewServer(g)
	defer front.Close()
	get := func(path string) (int, string) {
		req, _ := http.NewRequest("GET", front.URL+path, nil)
		req.Header.Set("Cookie", "a=b")
		req.Header.Set("Authorization", "Bearer admin-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if code, body := get("/guided-login/0123456789ab?token=x"); code != 200 || body != "/guided-login/0123456789ab?token=x" {
		t.Fatal(code, body)
	}
	resp, err := http.Get(front.URL + "/guided-login/0123456789ab?token=html")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "sandbox ") || strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("viewer page must be sandboxed away from the panel, got %q", csp)
	}
	if !strings.Contains(string(page), `muse2api_lang:"en"`) || !strings.HasSuffix(string(page), "<body>view</body></html>") {
		t.Fatal(string(page))
	}
	for _, p := range []string{"/guided-login/0123456789ab", "/guided-login/not-hex?token=x"} {
		if code, _ := get(p); code != 404 {
			t.Fatalf("%s = %d", p, code)
		}
	}
	g.cfg.Muse.Enabled = false
	if code, _ := get("/guided-login/0123456789ab?token=x"); code != 404 {
		t.Fatal("viewer open while Muse is disabled")
	}
}

func TestMuseOnlyEndpoints(t *testing.T) {
	g := newMuseGateway(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"path":%q}`, r.URL.Path) })
	if got := decodedMuse(t, g.call(t, 200, "POST", "/v1/messages/count_tokens", `{"model":"muse-spark","messages":[]}`)); got["path"] != "/v1/messages/count_tokens" {
		t.Fatal(got)
	}
	g.call(t, 200, "POST", "/v1/responses/compact", `{"model":"muse-spark"}`)
	g.call(t, 400, "POST", "/v1/responses/compact", `{"model":"gpt-5"}`)
}
