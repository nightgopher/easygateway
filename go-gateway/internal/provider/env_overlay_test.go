package provider

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// keyedProvidersYAML 生成两个靠 .env 取 key 的 provider：alpha 用 keyA，beta 用 keyB。
func keyedProvidersYAML(includeBeta bool, keyA, keyB string) string {
	var b strings.Builder
	b.WriteString("providers:\n  - name: alpha\n    type: openai\n    url: https://alpha.invalid/v1/chat/completions\n")
	fmt.Fprintf(&b, "    api_key_env: %s\n    models:\n      - id: alpha-model\n        capabilities: [text, streaming]\n", keyA)
	if includeBeta {
		b.WriteString("  - name: beta\n    type: openai\n    url: https://beta.invalid/v1/chat/completions\n")
		fmt.Fprintf(&b, "    api_key_env: %s\n    models:\n      - id: beta-model\n        capabilities: [text, streaming]\n", keyB)
	}
	b.WriteString("chains:\n  coding: [alpha-model]\n")
	return b.String()
}

func apiKeyOf(t *testing.T, router *Router, model string) string {
	t.Helper()
	chain, err := router.Route(model)
	if err != nil || len(chain) == 0 {
		t.Fatalf("route %s: %v (chain length %d)", model, err, len(chain))
	}
	return chain[0].APIKey()
}

// 热加载必须看得到启动之后才写进 .env 的 key：这是 gateway provider add 的收尾一步，
// 以前要重启进程才生效。
func TestConfigReloadReadsEnvFileChangedAfterStartup(t *testing.T) {
	t.Cleanup(func() { SetEnvOverlay(nil) })
	const keyA, keyB = "RELOAD_ADDED_KEY_ALPHA", "RELOAD_ADDED_KEY_BETA"
	for _, key := range []string{keyA, keyB} {
		if _, ok := os.LookupEnv(key); ok {
			t.Fatalf("%s already defined in the process environment", key)
		}
	}
	dir := t.TempDir()
	path, envPath := filepath.Join(dir, "providers.yaml"), filepath.Join(dir, ".env")
	writeFile := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(path, keyedProvidersYAML(false, keyA, keyB))
	writeFile(envPath, keyA+"=a1\n")

	router := NewRouter(nil)
	reloader := NewConfigReloader(router, path, nil, nil)
	reloader.SetEnvFile(envPath)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := apiKeyOf(t, router, "alpha-model"); got != "a1" {
		t.Fatalf("alpha key = %q, want a1", got)
	}

	// 新 provider 的 key 还没写进 .env：重载必须失败并保留旧配置，而不是静默丢掉它。
	writeFile(path, keyedProvidersYAML(true, keyA, keyB))
	if _, err := reloader.Reload(); err == nil || !strings.Contains(err.Error(), "beta") {
		t.Fatalf("provider without key accepted: %v", err)
	}
	if _, err := router.Route("alpha-model"); err != nil {
		t.Fatalf("failed reload damaged the active route: %v", err)
	}

	// 把 key 写进 .env：下一次重载即生效，全程不需要重启。
	writeFile(envPath, keyA+"=a1\n"+keyB+"=b1\n")
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := apiKeyOf(t, router, "beta-model"); got != "b1" {
		t.Fatalf("beta key = %q, want b1", got)
	}

	// 轮换已有 provider 的 key 同样随重载生效。
	writeFile(envPath, keyA+"=a2\n"+keyB+"=b1\n")
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := apiKeyOf(t, router, "alpha-model"); got != "a2" {
		t.Fatalf("rotated alpha key = %q, want a2", got)
	}

	// 进程环境里已有的变量优先级高于 .env，与启动时 godotenv.Load 的行为一致。
	t.Setenv(keyA, "from-process")
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := apiKeyOf(t, router, "alpha-model"); got != "from-process" {
		t.Fatalf("process environment must win over .env, got %q", got)
	}
}

// .env 读不出来（权限、IO）时含义未知：保留上一次读到的内容，不能当成空而让所有
// provider 一起失去凭据。
func TestConfigReloadKeepsEnvOverlayWhenEnvFileUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not enforced on windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	t.Cleanup(func() { SetEnvOverlay(nil) })
	const key = "RELOAD_UNREADABLE_KEY"
	if _, ok := os.LookupEnv(key); ok {
		t.Fatalf("%s already defined in the process environment", key)
	}
	dir := t.TempDir()
	path, envPath := filepath.Join(dir, "providers.yaml"), filepath.Join(dir, ".env")
	body := keyedProvidersYAML(false, key, "")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte(key+"=kept\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	router := NewRouter(nil)
	reloader := NewConfigReloader(router, path, nil, nil)
	reloader.SetEnvFile(envPath)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(envPath, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(envPath, 0o600) })
	if _, err := reloader.Reload(); err != nil {
		t.Fatalf("unreadable .env must keep the previous overlay: %v", err)
	}
	if got := apiKeyOf(t, router, "alpha-model"); got != "kept" {
		t.Fatalf("key = %q after unreadable .env, want kept", got)
	}
}

func TestEnvValuePrefersProcessEnvironment(t *testing.T) {
	t.Cleanup(func() { SetEnvOverlay(nil) })
	t.Setenv("ENV_VALUE_TEST_KEY", "from-process")
	SetEnvOverlay(map[string]string{"ENV_VALUE_TEST_KEY": "from-file", "ENV_VALUE_FILE_ONLY": "file-only"})
	if got, _ := envValue("ENV_VALUE_TEST_KEY"); got != "from-process" {
		t.Fatalf("envValue = %q, want from-process", got)
	}
	if got, ok := envValue("ENV_VALUE_FILE_ONLY"); !ok || got != "file-only" {
		t.Fatalf("envValue(file only) = %q, %v", got, ok)
	}
	if _, ok := envValue("ENV_VALUE_UNDEFINED"); ok {
		t.Fatal("undefined variable reported as defined")
	}
	// SetEnvOverlay 复制入参：调用方之后改原映射不影响覆盖层。
	source := map[string]string{"ENV_VALUE_COPIED": "before"}
	SetEnvOverlay(source)
	source["ENV_VALUE_COPIED"] = "after"
	if got, _ := envValue("ENV_VALUE_COPIED"); got != "before" {
		t.Fatalf("overlay was not copied, got %q", got)
	}
}
