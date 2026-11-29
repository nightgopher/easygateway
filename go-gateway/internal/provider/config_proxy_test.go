package provider

import (
	"strings"
	"testing"
)

func proxyTestConfig(proxy string) []byte {
	return []byte(`
cors:
  allowed_origins: []
providers:
  - name: p1
    type: openai
    url: https://example.invalid/v1/chat/completions
    api_key_env: PROXY_TEST_KEY
    allow_no_key: true
    proxy: ` + proxy + `
    models:
      - id: m1
        capabilities: [text]
chains:
  coding: [m1]
`)
}

func TestParseProvidersConfigAcceptsValidProxySpecs(t *testing.T) {
	for _, spec := range []string{`""`, `direct`, `"http://127.0.0.1:7890"`, `"socks5://127.0.0.1:1080"`} {
		if _, err := parseProvidersConfig(proxyTestConfig(spec)); err != nil {
			t.Fatalf("proxy %s should parse: %v", spec, err)
		}
	}
}

func TestParseProvidersConfigRejectsInvalidProxySpec(t *testing.T) {
	for _, spec := range []string{`"not a url"`, `"no-host"`, `"ftp://x"`} {
		_, err := parseProvidersConfig(proxyTestConfig(spec))
		if err == nil {
			t.Fatalf("proxy %s should be rejected", spec)
		}
		if !strings.Contains(err.Error(), "p1") {
			t.Fatalf("error should name the provider, got: %v", err)
		}
	}
}

func TestProviderConfigProxyReachesProviderInstance(t *testing.T) {
	t.Setenv("PROXY_TEST_KEY", "k")
	configured, err := NewOpenAIProviderFromConfig(&ProviderConfig{
		Name:      "p1",
		Type:      "openai",
		URL:       "https://example.invalid/v1/chat/completions",
		APIKeyEnv: "PROXY_TEST_KEY",
		Proxy:     ProxySpecDirect,
		Models:    []ModelConfig{{ID: "m1"}},
	})
	if err != nil {
		t.Fatalf("expected provider to configure: %v", err)
	}
	openai, ok := configured.(*OpenAIProvider)
	if !ok {
		t.Fatalf("expected *OpenAIProvider, got %T", configured)
	}
	if got := transportProxy(t, openai.client.Transport, "https://example.invalid"); got != nil {
		t.Fatalf("proxy: direct must bypass environment proxy, got %v", got)
	}
}
