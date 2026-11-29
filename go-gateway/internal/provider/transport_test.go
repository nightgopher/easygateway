package provider

import (
	"net/http"
	"net/url"
	"testing"
)

// transportProxy 求给定 transport 对 url 的代理解析结果（nil 表示直连）。
func transportProxy(t *testing.T, transport http.RoundTripper, target string) *url.URL {
	t.Helper()
	tr, ok := transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", transport)
	}
	if tr.Proxy == nil {
		return nil
	}
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	got, err := tr.Proxy(req)
	if err != nil {
		t.Fatalf("transport.Proxy: %v", err)
	}
	return got
}

func TestTransportWithProxyDirectForcesNoProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")

	transport, err := TransportWithProxy(ProxySpecDirect)
	if err != nil {
		t.Fatalf("direct spec should be valid: %v", err)
	}
	if got := transportProxy(t, transport, "https://example.invalid"); got != nil {
		t.Fatalf("direct must bypass environment proxy, got %v", got)
	}
}

func TestTransportWithProxyURLPinsProxy(t *testing.T) {
	transport, err := TransportWithProxy("http://127.0.0.1:7890")
	if err != nil {
		t.Fatalf("url spec should be valid: %v", err)
	}
	got := transportProxy(t, transport, "https://example.invalid")
	if got == nil || got.Host != "127.0.0.1:7890" {
		t.Fatalf("expected pinned proxy 127.0.0.1:7890, got %v", got)
	}
}

func TestTransportWithProxyEmptyKeepsEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")

	transport, err := TransportWithProxy("")
	if err != nil {
		t.Fatalf("empty spec should be valid: %v", err)
	}
	got := transportProxy(t, transport, "https://example.invalid")
	if got != nil {
		t.Fatalf("no environment proxy expected, got %v", got)
	}
}

func TestTransportWithProxyRejectsInvalidSpec(t *testing.T) {
	for _, spec := range []string{"not a url", "no-host", "://bad"} {
		if _, err := TransportWithProxy(spec); err == nil {
			t.Fatalf("spec %q should be rejected", spec)
		}
	}
}

func TestNewOpenAIProviderAppliesProxySpec(t *testing.T) {
	p := NewOpenAIProvider(&Config{Name: "glm", Proxy: "http://127.0.0.1:7890"})
	got := transportProxy(t, p.client.Transport, "https://example.invalid")
	if got == nil || got.Host != "127.0.0.1:7890" {
		t.Fatalf("openai provider should honor proxy spec, got %v", got)
	}
}

func TestNewSystemOneProviderAppliesProxySpec(t *testing.T) {
	p := NewSystemOneProvider(&Config{Name: "s1", Proxy: ProxySpecDirect}, true)
	if got := transportProxy(t, p.client.Transport, "https://example.invalid"); got != nil {
		t.Fatalf("systemone provider direct spec should bypass proxy, got %v", got)
	}
}

func TestNewChatGPTProviderWithAuthPathAppliesProxySpec(t *testing.T) {
	p := NewChatGPTProviderWithAuthPath(ProxySpecDirect, "")
	if got := transportProxy(t, p.client.Transport, "https://example.invalid"); got != nil {
		t.Fatalf("chatgpt direct spec should bypass proxy, got %v", got)
	}
}
