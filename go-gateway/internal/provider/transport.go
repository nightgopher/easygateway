package provider

import (
	"fmt"
	"net/http"
	"net/url"
)

// ProxySpecDirect 是 providers.yaml `proxy:` 的显式直连声明：无论进程环境里
// 有没有 HTTP(S)_PROXY，该 provider 一律不走代理。
const ProxySpecDirect = "direct"

// validateProxySpec 校验 proxy 声明，providers.yaml 加载期快速失败并带上
// provider 名。合法值：空（沿用环境变量）、direct（强制直连）、http/https/
// socks5 绝对 URL（net/http 代理解析支持的 scheme）。
func validateProxySpec(spec string) error {
	if spec == "" || spec == ProxySpecDirect {
		return nil
	}
	u, err := url.Parse(spec)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid proxy %q (use an absolute URL or %q)", spec, ProxySpecDirect)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return nil
	default:
		return fmt.Errorf("invalid proxy scheme %q (use http, https, socks5 or %q)", u.Scheme, ProxySpecDirect)
	}
}

// TransportWithProxy 按 proxy 声明构造传输层（克隆 DefaultTransport，保留系统
// TLS 与连接池设置，调用方可继续覆盖 ResponseHeaderTimeout 等字段）：
//
//   - ""      ：保持 Go 默认行为（HTTP(S)_PROXY / NO_PROXY 环境变量生效）；
//   - "direct"：显式直连，忽略环境代理；
//   - 绝对 URL：钉死该代理（scheme 由 net/http 支持，如 http/https/socks5）。
//
// 每个 provider 实例独享一份克隆，互不共享连接池；声明非法时返回错误，由调用
// 方决定回退策略（加载期已校验，正常路径到不了这里）。
func TransportWithProxy(spec string) (*http.Transport, error) {
	var transport *http.Transport
	if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = defaultTransport.Clone()
	} else {
		transport = &http.Transport{}
	}
	switch spec {
	case "":
		// 保留克隆自 DefaultTransport 的 ProxyFromEnvironment。
	case ProxySpecDirect:
		transport.Proxy = nil
	default:
		proxyURL, err := url.Parse(spec)
		if err != nil || proxyURL.Scheme == "" || proxyURL.Host == "" {
			return nil, validateProxySpec(spec)
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	return transport, nil
}
