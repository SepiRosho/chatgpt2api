package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

type TaskHandler struct {
	service  *service.TaskService
	resolver *localImageResolver
}

func NewTaskHandler(service *service.TaskService, uploads *service.UploadService, images *service.ImageService, cfg *config.Config) *TaskHandler {
	return &TaskHandler{service: service, resolver: newLocalImageResolver(uploads, images, cfg)}
}
func (h *TaskHandler) RegisterRoutes(router *gin.RouterGroup) {
	router.GET("/tasks", h.list)
	router.POST("/tasks/image-generation", h.imageGeneration)
	router.POST("/tasks/image-edit", h.imageEdit)
}

func (h *TaskHandler) list(c *gin.Context) {
	ids := []int64{}
	for _, value := range splitQuery(c.Query("ids")) {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			writeError(c, http.StatusBadRequest, errors.New("任务编号格式不正确"))
			return
		}
		ids = append(ids, id)
	}
	caller := identity(c)
	items, missing, err := h.service.List(c.Request.Context(), caller.ID, ids, splitQuery(c.Query("type")))
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		result = append(result, h.service.TaskPayload(item, caller.LocalPaths))
	}
	writeResult(c, gin.H{"items": result, "missing_ids": missing}, err)
}
func (h *TaskHandler) imageGeneration(c *gin.Context) {
	var body ImageGenerationRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, http.StatusBadRequest, errors.New("请填写图片描述"))
		return
	}
	if body.Count == 0 {
		body.Count = 1
	}
	if body.Count < 1 || body.Count > 4 {
		writeError(c, http.StatusBadRequest, errors.New("n must be between 1 and 4"))
		return
	}
	if body.Quality == "" {
		body.Quality = "auto"
	}
	if !pinAccountID(c, h.service.ResolveAccountPin, body.AccountID) {
		return
	}
	if err := service.ValidateCallbackURL(body.CallbackURL); err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	submission, err := h.service.SubmitImage(c.Request.Context(), identity(c), service.ImageRequest{Prompt: body.Prompt, Model: body.Model, Count: body.Count, Size: body.Size, Quality: body.Quality, ResponseFormat: "url", BaseURL: requestBaseURL(c)}, body.HistoryID, body.TurnID, "image_generation", service.TaskOptions{CallbackURL: body.CallbackURL, IdempotencyKey: idempotencyKey(c)})
	h.writeTask(c, submission, err)
}
func (h *TaskHandler) imageEdit(c *gin.Context) {
	request, err := parseImageRequestWithResolver(c, h.resolver)
	if err != nil {
		writeError(c, http.StatusBadRequest, err)
		return
	}
	if len(request.Images) == 0 {
		writeError(c, http.StatusBadRequest, errors.New("image file or image_url is required"))
		return
	}
	if !pinAccountID(c, h.service.ResolveAccountPin, request.AccountID) {
		return
	}
	request.ResponseFormat = "url"
	submission, err := h.service.SubmitImage(c.Request.Context(), identity(c), request, request.HistoryID, request.TurnID, "image_edit", service.TaskOptions{CallbackURL: request.CallbackURL, IdempotencyKey: idempotencyKey(c)})
	h.writeTask(c, submission, err)
}
func (h *TaskHandler) writeTask(c *gin.Context, submission service.Submission, err error) {
	if err != nil {
		status, body := submitErrorPayload(err)
		c.JSON(status, gin.H{"detail": gin.H{"error": body["message"], "code": body["code"]}})
		return
	}
	if submission.Replayed {
		c.Header("Idempotent-Replayed", "true")
	}
	writeResult(c, h.service.TaskPayload(submission.Task, identity(c).LocalPaths), nil)
}
func splitQuery(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

type ImageGenerationRequest struct {
	Prompt    string `json:"prompt" binding:"required"`
	HistoryID *int64 `json:"history_id"`
	TurnID    *int64 `json:"turn_id"`
	Model     string `json:"model"`
	Count     int    `json:"n"`
	Size      string `json:"size"`
	Quality   string `json:"quality"`
	// CallbackURL receives a signed POST when the task finishes.
	CallbackURL string `json:"callback_url"`
	// AccountID pins the task to one pool account (see GET /api/pool/status).
	AccountID any `json:"account_id"`
}
