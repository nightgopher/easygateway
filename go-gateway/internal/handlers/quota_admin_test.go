package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nightgopher/easygateway/internal/quotaservice"
)

type fakeQuotaService struct {
	entries  []quotaservice.Entry
	status   quotaservice.Status
	refresh  int
	listOnly bool
}

func (f *fakeQuotaService) Entries() []quotaservice.Entry { return f.entries }
func (f *fakeQuotaService) Status() quotaservice.Status   { return f.status }
func (f *fakeQuotaService) Refresh(context.Context) []quotaservice.Entry {
	f.refresh++
	f.entries = []quotaservice.Entry{{Provider: "glm", Plan: "pro"}}
	return f.entries
}

func TestQuotaEndpointsListAndRefresh(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &fakeQuotaService{status: quotaservice.Status{IntervalSeconds: 600}}
	handler := NewQuotaHandler(service)
	engine := gin.New()
	engine.GET("/admin/quotas", handler.HandleList)
	engine.POST("/admin/quotas/refresh", handler.HandleRefresh)

	// 尚未刷新过：空列表（不是 null），带上刷新节奏。
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/quotas", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d: %s", w.Code, w.Body.String())
	}
	var payload struct {
		Quotas []map[string]any    `json:"quotas"`
		Status quotaservice.Status `json:"status"`
		Total  int                 `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Total != 0 || payload.Quotas == nil || payload.Status.IntervalSeconds != 600 {
		t.Fatalf("payload = %s", w.Body.String())
	}
	if service.refresh != 0 {
		t.Fatal("GET must not refresh")
	}

	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/quotas/refresh", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("POST status = %d: %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if service.refresh != 1 || payload.Total != 1 || payload.Quotas[0]["provider"] != "glm" || payload.Quotas[0]["plan"] != "pro" {
		t.Fatalf("refresh payload = %s (refresh calls: %d)", w.Body.String(), service.refresh)
	}
}
