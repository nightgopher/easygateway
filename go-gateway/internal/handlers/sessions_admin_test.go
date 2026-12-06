package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nightgopher/easygateway/internal/archive"
	"github.com/nightgopher/easygateway/internal/storage"
)

func sessionTestStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "test.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func saveArchivedRequest(t *testing.T, store *storage.SQLiteStore, at time.Time, sessionID, model string, status archive.Status) {
	t.Helper()
	a := archive.NewArchive()
	a.Timestamp, a.SessionID, a.Model, a.Provider = at, sessionID, model, "glm"
	a.Protocol, a.Status = archive.ProtocolMessages, status
	a.InputTokens, a.OutputTokens = 12, 4
	if err := store.SaveArchive(a); err != nil {
		t.Fatal(err)
	}
}

func sessionCall(engine *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	engine.ServeHTTP(w, req)
	return w
}

func TestSessionEndpointsWithoutStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := NewSessionHandler(nil)
	engine := gin.New()
	engine.GET("/admin/sessions", handler.HandleList)
	engine.GET("/admin/sessions/:key", handler.HandleDetail)
	engine.POST("/admin/sessions/backfill", handler.HandleBackfill)

	// 列表端点对未启用的部署也返回 200：管理端不需要为它做特例。
	w := sessionCall(engine, http.MethodGet, "/admin/sessions", "")
	var payload struct {
		Enabled        bool     `json:"enabled"`
		Sessions       []any    `json:"sessions"`
		SessionHeaders []string `json:"session_headers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || payload.Enabled || payload.Sessions == nil || len(payload.SessionHeaders) != 3 {
		t.Fatalf("disabled listing: %d %s", w.Code, w.Body.String())
	}
	for _, route := range []struct{ method, path string }{{http.MethodGet, "/admin/sessions/x"}, {http.MethodPost, "/admin/sessions/backfill"}} {
		if w := sessionCall(engine, route.method, route.path, ""); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: status %d, want 503", route.method, route.path, w.Code)
		}
	}
}

func TestSessionEndpointsListDetailAndBackfill(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := sessionTestStore(t)
	handler := NewSessionHandler(store)
	engine := gin.New()
	engine.GET("/admin/sessions", handler.HandleList)
	engine.GET("/admin/sessions/:key", handler.HandleDetail)
	engine.POST("/admin/sessions/backfill", handler.HandleBackfill)

	now := time.Now().UTC()
	saveArchivedRequest(t, store, now.Add(-2*time.Second), "pi-session", "glm-5.3", archive.StatusCompleted)
	saveArchivedRequest(t, store, now.Add(-time.Second), "pi-session", "glm-5.3-flash", archive.StatusError)
	saveArchivedRequest(t, store, now, "", "glm-5.3", archive.StatusCompleted)

	w := sessionCall(engine, http.MethodGet, "/admin/sessions?limit=10&days=7", "")
	var list struct {
		Enabled  bool                 `json:"enabled"`
		Sessions []storage.SessionRow `json:"sessions"`
		Total    int                  `json:"total"`
		Limit    int                  `json:"limit"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !list.Enabled || list.Total != 1 || len(list.Sessions) != 1 || list.Limit != 10 {
		t.Fatalf("listing: %d %s", w.Code, w.Body.String())
	}
	key := list.Sessions[0].Key
	if key != "session:pi-session" || list.Sessions[0].Requests != 2 || list.Sessions[0].ErrorRequests != 1 {
		t.Fatalf("session row = %+v", list.Sessions[0])
	}

	w = sessionCall(engine, http.MethodGet, "/admin/sessions/"+url.PathEscape(key), "")
	var detail struct {
		Requests []storage.SessionRequestRow `json:"requests"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(detail.Requests) != 2 || detail.Requests[0].Model != "glm-5.3" {
		t.Fatalf("detail: %d %s", w.Code, w.Body.String())
	}
	if w := sessionCall(engine, http.MethodGet, "/admin/sessions/"+url.PathEscape("session:missing"), ""); w.Code != http.StatusNotFound {
		t.Fatalf("missing session: status %d, want 404", w.Code)
	}

	// 回填：已经索引过的归档不会重复累计。
	w = sessionCall(engine, http.MethodPost, "/admin/sessions/backfill", `{"after_id":0,"limit":50}`)
	var backfill struct {
		Scanned int   `json:"scanned"`
		Indexed int   `json:"indexed"`
		NextID  int64 `json:"next_id"`
		Done    bool  `json:"done"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &backfill); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || backfill.Scanned != 3 || backfill.Indexed != 2 || !backfill.Done {
		t.Fatalf("backfill: %d %s", w.Code, w.Body.String())
	}
	w = sessionCall(engine, http.MethodGet, "/admin/sessions", "")
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Sessions[0].Requests != 2 {
		t.Fatalf("backfill double counted: %+v", list.Sessions[0])
	}
	if w := sessionCall(engine, http.MethodPost, "/admin/sessions/backfill", `{"after_id":-1}`); w.Code != http.StatusBadRequest {
		t.Fatalf("negative cursor accepted: %d", w.Code)
	}
}
