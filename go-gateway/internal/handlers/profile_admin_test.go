package handlers

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nightgopher/easygateway/internal/metrics"
	"github.com/nightgopher/easygateway/internal/provider"
)

const routingProfileTestYAML = `providers:
  - name: test
    type: openai
    url: https://profiles.invalid/v1/chat/completions
    allow_no_key: true
    models:
      - id: a
        capabilities: [text, streaming]
      - id: b
        capabilities: [text, streaming]
chains:
  coding: [a, b]
`

func routingTestSetup(t *testing.T) (*gin.Engine, *provider.Router, *provider.ConfigReloader, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	logger := log.New(io.Discard, "", 0)
	path := filepath.Join(t.TempDir(), "providers.yaml")
	if err := os.WriteFile(path, []byte(routingProfileTestYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	router := provider.NewRouter(logger)
	reloader := provider.NewConfigReloader(router, path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	return engine, router, reloader, path
}

func callRouting(engine *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = bytes.NewBufferString(body)
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(method, path, reader))
	return w
}

func routingChainOrder(t *testing.T, router *provider.Router) []string {
	t.Helper()
	chain, err := router.Route("coding")
	if err != nil {
		t.Fatal(err)
	}
	order := make([]string, 0, len(chain))
	for _, p := range chain {
		order = append(order, p.(provider.BoundModelProvider).BoundModel())
	}
	return order
}

// 管理端调整路由优先级后，新顺序必须进 providers.yaml：否则下一次热加载就被还原。
func TestAdminRouteUpdateIsSavedToProvidersFile(t *testing.T) {
	engine, router, reloader, path := routingTestSetup(t)
	handler := NewAdminHandler(router, metrics.NewCollector(), log.New(io.Discard, "", 0), nil)
	handler.SetConfigReloader(reloader)
	engine.PUT("/admin/routes/:model", handler.HandleUpdateRoute)

	if w := callRouting(engine, http.MethodPut, "/admin/routes/coding", `{"providers":["b","a"]}`); w.Code != http.StatusOK {
		t.Fatalf("PUT route status = %d: %s", w.Code, w.Body.String())
	}
	cfg, err := provider.LoadProvidersConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Chains["coding"]; len(got) != 2 || got[0] != "b" || got[1] != "a" {
		t.Fatalf("saved order = %v, want [b a]", got)
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"route not in file": `/admin/routes/a`,
		"unknown member":    `/admin/routes/coding`,
	}
	bodies := map[string]string{
		"route not in file": `{"providers":["a"]}`,
		"unknown member":    `{"providers":["a","ghost"]}`,
	}
	for name, route := range cases {
		if w := callRouting(engine, http.MethodPut, route, bodies[name]); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (%s)", name, w.Code, w.Body.String())
		}
	}
	if w := callRouting(engine, http.MethodPut, "/admin/routes/coding", `{"providers":[]}`); w.Code != http.StatusBadRequest {
		t.Fatalf("empty providers: status = %d, want 400", w.Code)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("rejected route updates must not modify providers.yaml")
	}
}

func TestAdminProfilesSaveApplyAndDelete(t *testing.T) {
	engine, router, reloader, path := routingTestSetup(t)
	profiles := NewProfileHandler(reloader)
	engine.GET("/admin/profiles", profiles.HandleList)
	engine.PUT("/admin/profiles/:name", profiles.HandleSave)
	engine.POST("/admin/profiles/:name/apply", profiles.HandleApply)
	engine.DELETE("/admin/profiles/:name", profiles.HandleDelete)

	type listing struct {
		Profiles []provider.Profile `json:"profiles"`
		Active   string             `json:"active"`
		Applied  string             `json:"applied"`
	}
	list := func(method, route, body string, wantStatus int) listing {
		t.Helper()
		w := callRouting(engine, method, route, body)
		if w.Code != wantStatus {
			t.Fatalf("%s %s status = %d, want %d: %s", method, route, w.Code, wantStatus, w.Body.String())
		}
		var got listing
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s %s: %v", method, route, err)
		}
		return got
	}

	if got := list(http.MethodGet, "/admin/profiles", "", http.StatusOK); len(got.Profiles) != 0 || got.Active != "" {
		t.Fatalf("initial listing = %+v", got)
	}

	// 保存不切换：当前链仍是文件里的顺序。
	if got := list(http.MethodPut, "/admin/profiles/economy", `{"chains":{"coding":["b","a"]}}`, http.StatusOK); len(got.Profiles) != 1 || got.Profiles[0].Active || got.Active != "" {
		t.Fatalf("listing after save = %+v", got)
	}
	if order := routingChainOrder(t, router); order[0] != "a" || order[1] != "b" {
		t.Fatalf("saving a profile switched the live chain: %v", order)
	}

	if got := list(http.MethodPost, "/admin/profiles/economy/apply", "", http.StatusOK); got.Applied != "economy" || got.Active != "economy" {
		t.Fatalf("listing after apply = %+v", got)
	}
	if order := routingChainOrder(t, router); order[0] != "b" || order[1] != "a" {
		t.Fatalf("profile not applied to the live chain: %v", order)
	}

	if got := list(http.MethodDelete, "/admin/profiles/economy", "", http.StatusOK); len(got.Profiles) != 0 || got.Active != "" {
		t.Fatalf("listing after delete = %+v", got)
	}
	if cfg, err := provider.LoadProvidersConfig(path); err != nil {
		t.Fatal(err)
	} else if order := cfg.Chains["coding"]; order[0] != "b" || order[1] != "a" {
		t.Fatalf("deleting a profile must keep chains, got %v", order)
	}

	list(http.MethodPost, "/admin/profiles/missing/apply", "", http.StatusNotFound)
	list(http.MethodDelete, "/admin/profiles/missing", "", http.StatusNotFound)
	list(http.MethodPut, "/admin/profiles/bad", `{"chains":{"coding":["ghost"]}}`, http.StatusBadRequest)
	list(http.MethodPut, "/admin/profiles/empty", `{}`, http.StatusBadRequest)
}
