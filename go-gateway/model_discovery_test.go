package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgopher/easygateway/internal/provider"
)

// stubUpstream 模拟 openai 兼容上游的 /v1/models 端点，清单可变。
type stubUpstream struct {
	mu     sync.Mutex
	models []string
	srv    *httptest.Server
}

func newStubUpstream(t *testing.T, models []string) *stubUpstream {
	t.Helper()
	s := &stubUpstream{models: models}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		current := append([]string(nil), s.models...)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": current})
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *stubUpstream) set(models []string) {
	s.mu.Lock()
	s.models = models
	s.mu.Unlock()
}

// discoveryTestConfig 静态条目 gemini-3.8-flash-tiered 故意只声明 [text,
// streaming]：用于验证「配置优先」——发现器不得用基线+vision 覆盖它。
func discoveryTestConfig(upstream string) string {
	return fmt.Sprintf(`cors:
  allowed_origins: []
providers:
  - name: disc-test
    type: openai
    url: %s/v1/chat/completions
    api_key_env: DISC_TEST_KEY
    allow_no_key: true
    request_timeout_seconds: 5
    model_discovery:
      enabled: true
      interval_seconds: 1
      include:
        - "gemini-3.[89]-*"
        - "gemini-[4-9]-*"
      capability_rules:
        - match: "gemini-*"
          capabilities: [vision]
          input_modalities: [text, image]
    models:
      - id: gemini-3.8-flash-tiered
        capabilities: [text, streaming]
        input_modalities: [text]
chains:
  coding: [gemini-3.8-flash-tiered]
`, upstream)
}

func setupDiscoveryTest(t *testing.T, upstreamModels []string) (*stubUpstream, *provider.Router, *provider.ConfigReloader, *modelDiscoveryRegistry) {
	t.Helper()
	stub := newStubUpstream(t, upstreamModels)

	dir := t.TempDir()
	path := filepath.Join(dir, "providers.yaml")
	if err := os.WriteFile(path, []byte(discoveryTestConfig(stub.srv.URL)), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	logger := log.New(io.Discard, "", 0)
	router := provider.NewRouter(logger)
	native := provider.NewRouter(logger)
	reloader := provider.NewConfigReloader(router, path, nil, func(candidate *provider.Router) error {
		candidate.IncludeMissingConfiguration(native)
		return nil
	})
	if _, err := reloader.Reload(); err != nil {
		t.Fatalf("initial reload: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	registry := startModelDiscovery(ctx, router, native, reloader, path, logger)
	t.Cleanup(cancel)
	return stub, router, reloader, registry
}

// waitForModel 轮询等待模型出现（want=true）或消失（want=false），返回其元数据。
func waitForModel(t *testing.T, router *provider.Router, want bool, id string) provider.ModelInfo {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var found *provider.ModelInfo
		for _, info := range router.ListModelInfos() {
			if info.ID == id {
				match := info
				found = &match
				break
			}
		}
		if want && found != nil {
			return *found
		}
		if !want && found == nil {
			return provider.ModelInfo{}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for model %s (want present=%v)", id, want)
	return provider.ModelInfo{}
}

func TestModelDiscoveryRegistersFilteredModels(t *testing.T) {
	_, router, _, _ := setupDiscoveryTest(t, []string{
		"gemini-4-carbon-high",
		"gemini-3.8-flash-tiered",
		"gemini-3.5-flash-lite", // 3.8 之前：include 过滤掉
		"claude-opus-5-5-high",  // 非 gemini：过滤掉
	})

	info := waitForModel(t, router, true, "gemini-4-carbon-high")
	// 基线 text/tool_calling/streaming/reasoning + 规则叠加 vision。
	want := "text,tool_calling,streaming,reasoning,vision"
	if got := strings.Join(info.Capabilities, ","); got != want {
		t.Fatalf("discovered model capabilities=%v, want %s", info.Capabilities, want)
	}
	if strings.Join(info.InputModalities, ",") != "text,image" {
		t.Fatalf("discovered modalities=%v, want [text image]", info.InputModalities)
	}
	if info.Provider != "disc-test" {
		t.Fatalf("discovered model provider=%q, want disc-test", info.Provider)
	}

	waitForModel(t, router, true, "gemini-3.8-flash-tiered")
	waitForModel(t, router, false, "gemini-3.5-flash-lite")
	waitForModel(t, router, false, "claude-opus-5-5-high")
}

func TestModelDiscoveryStaticConfigWins(t *testing.T) {
	_, router, _, _ := setupDiscoveryTest(t, []string{"gemini-3.8-flash-tiered", "gemini-4-carbon-high"})
	info := waitForModel(t, router, true, "gemini-3.8-flash-tiered")
	// YAML 手动条目的能力声明必须原样保留，不被发现的基线+vision 覆盖。
	if strings.Join(info.Capabilities, ",") != "text,streaming" {
		t.Fatalf("static model capabilities=%v, want [text streaming]", info.Capabilities)
	}
	if strings.Join(info.InputModalities, ",") != "text" {
		t.Fatalf("static model modalities=%v, want [text]", info.InputModalities)
	}
}

func TestModelDiscoveryRemovesVanishedModels(t *testing.T) {
	stub, router, _, _ := setupDiscoveryTest(t, []string{"gemini-4-carbon-high", "gemini-4-argon-high"})
	waitForModel(t, router, true, "gemini-4-argon-high")

	stub.set([]string{"gemini-4-carbon-high"})
	waitForModel(t, router, false, "gemini-4-argon-high")
}

func TestModelDiscoveryFetchFailureKeepsCatalog(t *testing.T) {
	stub, router, _, registry := setupDiscoveryTest(t, []string{"gemini-4-carbon-high"})
	waitForModel(t, router, true, "gemini-4-carbon-high")

	// 上游清单清空 → 解析报「no models」→ 本轮按失败处理，现有清单保持。
	stub.set(nil)
	if _, err := registry.Refresh(context.Background(), "disc-test"); err == nil {
		t.Fatal("empty upstream list should surface as refresh error")
	}
	waitForModel(t, router, true, "gemini-4-carbon-high")
}

func TestModelDiscoveryDisabledProviderRejectedByRegistry(t *testing.T) {
	_, _, _, registry := setupDiscoveryTest(t, []string{"gemini-4-carbon-high"})
	if _, err := registry.Refresh(context.Background(), "some-other-provider"); err == nil {
		t.Fatal("refresh on a provider without discovery should fail")
	}
}

func TestModelDiscoveryHotSpawnOnConfigEnable(t *testing.T) {
	prev := registryScanInterval
	registryScanInterval = 20 * time.Millisecond
	t.Cleanup(func() { registryScanInterval = prev })

	stub := newStubUpstream(t, []string{"gemini-4-carbon-high"})
	dir := t.TempDir()
	path := filepath.Join(dir, "providers.yaml")
	plainConfig := fmt.Sprintf(`cors:
  allowed_origins: []
providers:
  - name: disc-test
    type: openai
    url: %s/v1/chat/completions
    api_key_env: DISC_TEST_KEY
    allow_no_key: true
    models:
      - id: gemini-3.8-flash-tiered
        capabilities: [text, streaming]
chains:
  coding: [gemini-3.8-flash-tiered]
`, stub.srv.URL)
	if err := os.WriteFile(path, []byte(plainConfig), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	logger := log.New(io.Discard, "", 0)
	router := provider.NewRouter(logger)
	native := provider.NewRouter(logger)
	reloader := provider.NewConfigReloader(router, path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatalf("initial reload: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startModelDiscovery(ctx, router, native, reloader, path, logger)

	// 初始配置未开启 discovery：稍等片刻也不应有动态模型出现。
	time.Sleep(100 * time.Millisecond)
	for _, info := range router.ListModelInfos() {
		if info.ID == "gemini-4-carbon-high" {
			t.Fatal("discovery should be inactive before enabling")
		}
	}

	// 配置热加上 model_discovery → 注册表扫描补启 runner → 模型自动出现。
	if err := os.WriteFile(path, []byte(discoveryTestConfig(stub.srv.URL)), 0o644); err != nil {
		t.Fatalf("update config: %v", err)
	}
	waitForModel(t, router, true, "gemini-4-carbon-high")
}

func TestModelDiscoverySurvivesYAMLReload(t *testing.T) {
	stub, router, reloader, _ := setupDiscoveryTest(t, []string{"gemini-4-carbon-high"})
	waitForModel(t, router, true, "gemini-4-carbon-high")

	// 启动与生产一致的文件监听（测试里用 20ms 快轮询），改 providers.yaml
	// 触发热重载：动态目录应经 extend 回调（IncludeMissingConfiguration）
	// 从 native 自动补挂回活动 router。
	watchCtx, cancelWatch := context.WithCancel(context.Background())
	defer cancelWatch()
	watchConfigFile(watchCtx, reloader, reloader.Status().Path, 20*time.Millisecond, log.New(io.Discard, "", 0))

	mutated := strings.Replace(discoveryTestConfig(stub.srv.URL), "request_timeout_seconds: 5", "request_timeout_seconds: 6", 1)
	if err := os.WriteFile(reloader.Status().Path, []byte(mutated), 0o644); err != nil {
		t.Fatalf("update config: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := reloader.Status(); s.Generation >= 2 && s.LastError == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if reloader.Status().Generation < 2 {
		t.Fatalf("reload did not happen, generation=%d", reloader.Status().Generation)
	}
	waitForModel(t, router, true, "gemini-4-carbon-high")
}
