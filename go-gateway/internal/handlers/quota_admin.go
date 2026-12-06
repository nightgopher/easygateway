package handlers

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/nightgopher/easygateway/internal/quotaservice"
)

// QuotaSource 提供套餐额度窗口的缓存与刷新能力。
type QuotaSource interface {
	Entries() []quotaservice.Entry
	Status() quotaservice.Status
	Refresh(ctx context.Context) []quotaservice.Entry
}

// QuotaHandler 暴露套餐额度窗口。
type QuotaHandler struct {
	service QuotaSource
}

// NewQuotaHandler 创建额度 handler。
func NewQuotaHandler(service QuotaSource) *QuotaHandler {
	return &QuotaHandler{service: service}
}

func (h *QuotaHandler) respond(c *gin.Context) {
	entries := h.service.Entries()
	if entries == nil {
		entries = []quotaservice.Entry{}
	}
	c.JSON(http.StatusOK, gin.H{"quotas": entries, "total": len(entries), "status": h.service.Status()})
}

// HandleList GET /admin/quotas 返回最近一次刷新到的额度窗口。
func (h *QuotaHandler) HandleList(c *gin.Context) {
	h.respond(c)
}

// HandleRefresh POST /admin/quotas/refresh 立即向上游读取一次并返回。
func (h *QuotaHandler) HandleRefresh(c *gin.Context) {
	h.service.Refresh(c.Request.Context())
	h.respond(c)
}
