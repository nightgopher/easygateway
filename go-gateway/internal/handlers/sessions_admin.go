package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/nightgopher/easygateway/internal/storage"
)

// SessionStore 是会话视图的数据来源。SQLite 实现随归档落库维护索引；没有持久化
// 时 handler 持有 nil，端点返回 enabled=false。
type SessionStore interface {
	ListSessions(limit, offset, days int) ([]storage.SessionRow, int, error)
	SessionRequests(key string, limit int) ([]storage.SessionRequestRow, error)
	BackfillSessions(afterArchiveID int64, limit int) (scanned, indexed, next int64, done bool, err error)
}

// SessionHandler 提供按会话聚合的请求视图。
type SessionHandler struct {
	store SessionStore
}

// NewSessionHandler 创建会话视图 handler；store 可为 nil。
func NewSessionHandler(store SessionStore) *SessionHandler {
	return &SessionHandler{store: store}
}

// sessionHeaders 是网关认的会话标识请求头。客户端不带其中任何一个时，请求仍会被
// 归档，但不会出现在会话视图里。
var sessionHeaders = []string{"X-Session-ID", "X-Conversation-ID", "x-session-affinity"}

func queryPositiveInt(c *gin.Context, name string, fallback int) int {
	raw := c.Query(name)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return fallback
	}
	return value
}

// HandleList GET /admin/sessions?limit=50&offset=0&days=30 按最近活动倒序列出会话。
func (h *SessionHandler) HandleList(c *gin.Context) {
	if h.store == nil {
		c.JSON(http.StatusOK, gin.H{"enabled": false, "sessions": []storage.SessionRow{}, "total": 0, "session_headers": sessionHeaders})
		return
	}
	limit, offset, days := queryPositiveInt(c, "limit", 50), queryPositiveInt(c, "offset", 0), queryPositiveInt(c, "days", 0)
	sessions, total, err := h.store.ListSessions(limit, offset, days)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"enabled": true, "sessions": sessions, "total": total,
		"limit": limit, "offset": offset, "session_headers": sessionHeaders,
	})
}

// HandleDetail GET /admin/sessions/:key 返回一个会话里按时间顺序的请求元数据。
func (h *SessionHandler) HandleDetail(c *gin.Context) {
	if h.store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "session index unavailable: persistence disabled"})
		return
	}
	key := c.Param("key")
	if key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "session key is required"})
		return
	}
	requests, err := h.store.SessionRequests(key, queryPositiveInt(c, "limit", 200))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if len(requests) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"key": key, "requests": requests, "total": len(requests)})
}

type sessionBackfillRequest struct {
	AfterID int64 `json:"after_id"`
	Limit   int   `json:"limit"`
}

// HandleBackfill POST /admin/sessions/backfill 把历史归档补进会话索引。归档表里
// 每行都带着完整正文，一次全量扫描会长时间占住唯一的数据库连接，所以按游标分批：
// 调用方拿着返回的 next_id 继续，直到 done 为 true。重复回填不会重复累计。
func (h *SessionHandler) HandleBackfill(c *gin.Context) {
	if h.store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "session index unavailable: persistence disabled"})
		return
	}
	var request sessionBackfillRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&request); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
			return
		}
	}
	if request.AfterID < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "after_id must not be negative"})
		return
	}
	scanned, indexed, next, done, err := h.store.BackfillSessions(request.AfterID, request.Limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"scanned": scanned, "indexed": indexed, "next_id": next, "done": done})
}
