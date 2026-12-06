package main

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgopher/easygateway/internal/provider"
)

const watchTestConfig = `cors:
  allowed_origins: []
providers:
  - name: watch-test
    type: openai
    url: https://watch-test.invalid/v1/chat/completions
    api_key_env: WATCH_TEST_KEY
    allow_no_key: true
    models:
      - id: watch-test-model
        capabilities: [text, streaming]
chains:
  watch-test-chain: [watch-test-model]
`

func TestWatchConfigFileReloadsOnChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "providers.yaml")
	if err := os.WriteFile(path, []byte(watchTestConfig), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	logger := log.New(io.Discard, "", 0)
	router := provider.NewRouter(logger)
	reloader := provider.NewConfigReloader(router, path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatalf("initial reload: %v", err)
	}
	if got := reloader.Status().Generation; got != 1 {
		t.Fatalf("initial generation = %d, want 1", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watchConfigFile(ctx, reloader, path, 20*time.Millisecond, logger)

	// 修改内容（模型 ID 与链引用同步改名）→ 自动热重载（generation 前进）。
	updated := strings.ReplaceAll(watchTestConfig, "watch-test-model", "watch-test-model-2")
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		t.Fatalf("update config: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := reloader.Status(); s.Generation >= 2 && s.LastError == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := reloader.Status().Generation; got < 2 {
		t.Fatalf("file change should trigger automatic reload, generation=%d", got)
	}

	// 写入坏配置 → 报错并保留旧配置（generation 不再前进）。
	if err := os.WriteFile(path, []byte("providers: [ { broken"), 0o644); err != nil {
		t.Fatalf("write broken config: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if reloader.Status().LastError != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if reloader.Status().LastError == "" {
		t.Fatalf("broken config should surface reload error")
	}
	if got := reloader.Status().Generation; got != 2 {
		t.Fatalf("failed reload must keep previous generation, got %d", got)
	}
}

func TestWatchConfigFileIgnoresTouchWithoutChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "providers.yaml")
	if err := os.WriteFile(path, []byte(watchTestConfig), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	logger := log.New(io.Discard, "", 0)
	router := provider.NewRouter(logger)
	reloader := provider.NewConfigReloader(router, path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatalf("initial reload: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watchConfigFile(ctx, reloader, path, 20*time.Millisecond, logger)

	// 内容不变只改 mtime（touch）：摘要不变，不得触发重载。
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := os.Chtimes(path, time.Now(), time.Now()); err != nil {
			t.Fatalf("touch config: %v", err)
		}
		if s := reloader.Status(); s.Generation != 1 || s.LastError != "" {
			t.Fatalf("touch without content change must not reload: %+v", s)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 只改 .env（例如轮换 key）、providers.yaml 一字不动，也必须触发重载：否则新 key
// 要到进程重启才被读到。
func TestWatchConfigFileReloadsOnEnvFileChange(t *testing.T) {
	t.Cleanup(func() { provider.SetEnvOverlay(nil) })
	if _, ok := os.LookupEnv("WATCH_TEST_KEY"); ok {
		t.Skip("WATCH_TEST_KEY is defined in the process environment")
	}
	dir := t.TempDir()
	path, envPath := filepath.Join(dir, "providers.yaml"), filepath.Join(dir, ".env")
	// 去掉 allow_no_key，让 provider 真正依赖 .env 里的 key。
	body := strings.ReplaceAll(watchTestConfig, "    allow_no_key: true\n", "")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(envPath, []byte("WATCH_TEST_KEY=one\n"), 0o600); err != nil {
		t.Fatalf("write env: %v", err)
	}

	logger := log.New(io.Discard, "", 0)
	router := provider.NewRouter(logger)
	reloader := provider.NewConfigReloader(router, path, nil, nil)
	reloader.SetEnvFile(envPath)
	if _, err := reloader.Reload(); err != nil {
		t.Fatalf("initial reload: %v", err)
	}
	currentKey := func() string {
		chain, err := router.Route("watch-test-model")
		if err != nil || len(chain) == 0 {
			t.Fatalf("route: %v (chain length %d)", err, len(chain))
		}
		return chain[0].APIKey()
	}
	if got := currentKey(); got != "one" {
		t.Fatalf("initial key = %q, want one", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watchConfigFile(ctx, reloader, path, 20*time.Millisecond, logger)

	if err := os.WriteFile(envPath, []byte("WATCH_TEST_KEY=two\n"), 0o600); err != nil {
		t.Fatalf("rotate key: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := reloader.Status(); s.Generation >= 2 && s.LastError == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := reloader.Status().Generation; got < 2 {
		t.Fatalf(".env change should trigger automatic reload, generation=%d", got)
	}
	if got := currentKey(); got != "two" {
		t.Fatalf("rotated key = %q, want two", got)
	}
}
