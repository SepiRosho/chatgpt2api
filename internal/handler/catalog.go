package handler

import (
	"context"
	"maps"
	"net/http"
	"strconv"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

type CatalogHandler struct {
	service *service.CatalogService
	config  *config.Config
}

func NewCatalogHandler(service *service.CatalogService, config *config.Config) *CatalogHandler {
	return &CatalogHandler{service: service, config: config}
}

func (h *CatalogHandler) RegisterRoutes(router *gin.RouterGroup) { router.GET("/models", h.list) }

func (h *CatalogHandler) list(c *gin.Context) {
	refresh, _ := strconv.ParseBool(c.Query("refresh"))
	ids, err := h.service.List(c.Request.Context(), refresh)
	if err != nil {
		writeError(c, http.StatusBadGateway, err)
		return
	}
	seen := map[string]bool{}
	data := make([]gin.H, 0, len(ids))
	for _, id := range ids {
		seen[id] = true
		item := gin.H{"id": id, "object": "model", "created": 0, "owned_by": "chatgpt2api", "permission": []any{}, "root": id, "parent": nil}
		if id == h.config.ImageModelName {
			item["type"] = "image"
		}
		data = append(data, item)
	}
	if client := h.service.Muse; client.Enabled() {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		defer cancel()
		models, _ := client.Models(ctx)
		for _, m := range models {
			id, _ := m["id"].(string)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			item := maps.Clone(m)
			item["owned_by"], item["object"] = "muse", "model"
			data = append(data, item)
		}
	}
	c.JSON(http.StatusOK, gin.H{"object": "list", "data": data})
}
