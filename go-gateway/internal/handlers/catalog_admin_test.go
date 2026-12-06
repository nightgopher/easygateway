package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nightgopher/easygateway/internal/modelcatalog"
	"github.com/nightgopher/easygateway/internal/provider"
)

type fakeCatalog struct {
	refresh func(context.Context) (modelcatalog.SourceInfo, error)
}

func (f *fakeCatalog) Refresh(ctx context.Context) (modelcatalog.SourceInfo, error) {
	return f.refresh(ctx)
}

type fakeCatalogReloader struct {
	config  *provider.ProvidersConfig
	reloads int
	err     error
}

func (f *fakeCatalogReloader) AppliedConfig() *provider.ProvidersConfig { return f.config }
func (f *fakeCatalogReloader) Reload() (provider.ConfigReloadStatus, error) {
	f.reloads++
	return provider.ConfigReloadStatus{}, f.err
}

const handlerCatalog = `{"zhipuai-coding-plan": {"api": "https://open.bigmodel.cn/api/coding/paas/v4", "models": {
  "glm-5.3": {"tool_call": true, "limit": {"context": 1000000, "output": 131072}}
}}}`

func catalogRouter(t *testing.T, catalog CatalogRefresher, reloader CatalogReloader) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	handler := NewCatalogHandler(catalog, reloader)
	engine := gin.New()
	engine.GET("/admin/models/catalog", handler.HandleInfo)
	engine.POST("/admin/models/catalog/refresh", handler.HandleRefresh)
	return engine
}

func callJSON(t *testing.T, engine *gin.Engine, method, path string, out any) int {
	t.Helper()
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	if out != nil && w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code
}

func TestCatalogEndpointsWithoutCatalog(t *testing.T) {
	engine := catalogRouter(t, &fakeCatalog{}, &fakeCatalogReloader{})
	var status provider.ModelCatalogStatus
	if code := callJSON(t, engine, http.MethodGet, "/admin/models/catalog", &status); code != http.StatusOK {
		t.Fatalf("GET status = %d", code)
	}
	// 目录未加载：enabled=false，bindings 是空数组而不是 null。
	if status.Enabled || status.Bindings == nil {
		t.Fatalf("status = %+v", status)
	}
}

func TestCatalogEndpointsReportBindingsAndRefresh(t *testing.T) {
	provider.SetModelCatalog(nil)
	t.Cleanup(func() { provider.SetModelCatalog(nil) })

	engine := catalogRouter(t, &fakeCatalog{refresh: func(context.Context) (modelcatalog.SourceInfo, error) {
		return modelcatalog.SourceInfo{}, errors.New("fetch https://models.dev/api.json: HTTP 503")
	}}, &fakeCatalogReloader{})
	if code := callJSON(t, engine, http.MethodPost, "/admin/models/catalog/refresh", nil); code != http.StatusBadGateway {
		t.Fatalf("failed refresh status = %d, want 502", code)
	}

	// 刷新成功后目录可用：按生效配置报告每个 provider 的绑定情况，并重新加载一次配置。
	refreshes := 0
	reloader := &fakeCatalogReloader{config: &provider.ProvidersConfig{Providers: []provider.ProviderConfig{
		{Name: "glm", Type: "openai", URL: "https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", Models: []provider.ModelConfig{{ID: "glm-5.3"}, {ID: "glm-x"}}},
		{Name: "chatgpt", Type: "chatgpt", URL: "https://chatgpt.com/backend-api", Models: []provider.ModelConfig{{ID: "gpt-6.1-sol"}}},
	}}}
	catalog, err := modelcatalog.Parse([]byte(handlerCatalog))
	if err != nil {
		t.Fatal(err)
	}
	engine = catalogRouter(t, &fakeCatalog{refresh: func(context.Context) (modelcatalog.SourceInfo, error) {
		refreshes++
		provider.SetModelCatalog(catalog)
		return catalog.Info(), nil
	}}, reloader)

	var status provider.ModelCatalogStatus
	if code := callJSON(t, engine, http.MethodGet, "/admin/models/catalog", &status); code != http.StatusOK || status.Enabled || refreshes != 0 {
		t.Fatalf("GET must only report: code=%d status=%+v refreshes=%d", code, status, refreshes)
	}
	if code := callJSON(t, engine, http.MethodPost, "/admin/models/catalog/refresh", &status); code != http.StatusOK {
		t.Fatalf("refresh status = %d", code)
	}
	if refreshes != 1 || reloader.reloads != 1 || !status.Enabled || status.ReloadError != "" || len(status.Bindings) != 2 {
		t.Fatalf("refresh: %+v reloads=%d", status, reloader.reloads)
	}
	want := []provider.CatalogBinding{
		{Provider: "glm", Catalog: "zhipuai-coding-plan", Match: "inferred", Models: 2, Found: 1},
		{Provider: "chatgpt", Match: "disabled", Models: 1, Found: 0},
	}
	if status.Bindings[0] != want[0] || status.Bindings[1] != want[1] {
		t.Fatalf("bindings = %+v", status.Bindings)
	}

	// 目录刷新成功但配置重新加载失败：仍返回新目录，并说明补全结果尚未生效。
	reloader.err = errors.New("provider glm could not initialize model glm-5.3; previous configuration retained")
	if code := callJSON(t, engine, http.MethodPost, "/admin/models/catalog/refresh", &status); code != http.StatusOK {
		t.Fatalf("refresh status = %d", code)
	}
	if !status.Enabled || !strings.Contains(status.ReloadError, "previous configuration retained") {
		t.Fatalf("reload failure not reported: %+v", status)
	}
}

// 没有生效配置（启动阶段）时也能应答，不会因为空指针崩溃。
func TestCatalogEndpointsWithoutAppliedConfig(t *testing.T) {
	provider.SetModelCatalog(nil)
	engine := catalogRouter(t, &fakeCatalog{refresh: func(context.Context) (modelcatalog.SourceInfo, error) {
		return modelcatalog.SourceInfo{}, nil
	}}, &fakeCatalogReloader{})
	var status provider.ModelCatalogStatus
	if code := callJSON(t, engine, http.MethodGet, "/admin/models/catalog", &status); code != http.StatusOK || status.Bindings == nil {
		t.Fatalf("code=%d status=%+v", code, status)
	}
	if code := callJSON(t, engine, http.MethodPost, "/admin/models/catalog/refresh", &status); code != http.StatusOK {
		t.Fatalf("refresh status = %d", code)
	}
}
