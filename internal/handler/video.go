package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

// defaultVideoTimeout covers the sidecar's queue plus its own limit, which since muse2api 1.6.19 is
// up to 840 s for a 21-30 s clip and doesn't count time spent queued.
const defaultVideoTimeout = 30 * time.Minute

func (h *AIHandler) registerVideos(router *gin.RouterGroup) {
	router.POST("/videos", h.createVideo)
	router.POST("/videos/generations", h.createVideo)
	router.GET("/videos/:id", h.getVideo)
	router.GET("/videos/:id/content", h.getVideo)
}

func RegisterPublicVideos(engine *gin.Engine) {
	engine.GET("/videos/*path", func(c *gin.Context) { serveVideo(c, strings.TrimPrefix(c.Param("path"), "/")) })
}
func serveVideo(c *gin.Context, rel string) {
	file, err := service.OpenVideo(rel)
	if err != nil {
		c.Status(404)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		c.Status(404)
		return
	}
	c.Header("Content-Type", "video/mp4")
	http.ServeContent(c.Writer, c.Request, "video.mp4", info.ModTime(), file)
}

func (h *AIHandler) createVideo(c *gin.Context) {
	var body map[string]any
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, 400, err)
		return
	}
	client := h.service.Muse
	if !allowMuse(c, client, body["account_id"]) {
		return
	}
	prompt, _ := body["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		museError(c, 400, "invalid_prompt", "prompt is required")
		return
	}
	model, _ := body["model"].(string)
	if model == "" {
		model = "muse-video-2.0"
		body["model"] = model
	}
	if !client.IsVideoModel(model) {
		museError(c, 400, "invalid_model", "Expected a Muse video model")
		return
	}
	timeout := defaultVideoTimeout
	if v, ok := body["timeout"]; ok {
		seconds, ok := v.(float64)
		if !ok || seconds <= 0 || seconds > float64((1<<63-1)/int64(time.Second)) {
			museError(c, 400, "invalid_timeout", "timeout must be positive seconds")
			return
		}
		timeout = time.Duration(seconds * float64(time.Second))
	}
	callback, _ := body["callback_url"].(string)
	callback = firstNonEmpty(c.Query("callback_url"), callback)
	delete(body, "callback_url")
	delete(body, "account_id")
	submission, err := h.tasks.SubmitVideo(c.Request.Context(), identity(c), body, requestBaseURL(c), timeout, service.TaskOptions{CallbackURL: callback, IdempotencyKey: idempotencyKey(c)})
	if err != nil {
		status, payload := submitErrorPayload(err)
		c.JSON(status, gin.H{"error": payload})
		return
	}
	task := submission.Task
	if submission.Replayed {
		c.Header("Idempotent-Replayed", "true")
	}
	id := strconv.FormatInt(task.ID, 10)
	c.Header("X-Task-Id", id)
	c.JSON(200, gin.H{"id": id, "task_id": task.ID, "object": "video", "model": task.Model, "created_at": task.CreatedAt.Unix(), "status": "queued", "progress": 0})
}

func (h *AIHandler) getVideo(c *gin.Context) {
	if !allowMuse(c, h.service.Muse, nil) {
		return
	}
	caller := identity(c)
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		museError(c, 404, "video_not_found", "Video not found")
		return
	}
	task, err := h.tasks.VideoTask(c.Request.Context(), caller.ID, id)
	if errors.Is(err, repository.ErrNotFound) {
		museError(c, 404, "video_not_found", "Video not found")
		return
	}
	if err != nil {
		writeError(c, 500, err)
		return
	}
	status := map[string]string{"queued": "queued", "running": "in_progress", "success": "completed", "error": "failed"}[task.Status]
	progress, _ := strconv.Atoi(task.Progress)
	payload := gin.H{"id": strconv.FormatInt(id, 10), "object": "video", "model": task.Model, "status": status, "progress": progress, "created_at": task.CreatedAt.Unix(), "completed_at": nil, "error": nil, "url": ""}
	if task.EndedAt != nil {
		payload["completed_at"] = task.EndedAt.Unix()
	}
	if task.Error != "" {
		payload["error"] = gin.H{"message": task.Error}
	}
	var rel string
	if task.Status == "success" && len(task.Results) > 0 {
		rel = task.Results[0].Path
		payload["url"] = task.Results[0].URL
		if caller.LocalPaths {
			payload["local_path"] = service.VideoPath(rel)
		}
	}
	if strings.HasSuffix(c.Request.URL.Path, "/content") {
		if rel == "" {
			museError(c, 404, "video_not_ready", "Video is not ready")
			return
		}
		serveVideo(c, rel)
		return
	}
	c.JSON(200, payload)
}
