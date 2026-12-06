// Package planquota 读取按 key 售卖的套餐额度窗口（目前是智谱 GLM Coding
// Plan），供仪表盘展示“5 小时窗口已用 37%、14:12 重置”一类的信息。
//
// FetchZhipu 返回的错误从不回显 API key。
package planquota

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// DefaultTimeout 是额度请求的兜底时限：仪表盘同步等待这次请求，不能让卡住的
// 上游拖住整个页面。
const DefaultTimeout = 10 * time.Second

const (
	// zhipuQuotaPath 挂在 provider 的根地址（scheme + host）下，base URL 带不带
	// /api/coding/paas/v4 路径都不影响它。
	zhipuQuotaPath = "/api/monitor/usage/quota/limit"
	// userAgent 与 provider 包里其他上游请求用同一个朴素标识。
	userAgent = "go-llm-gateway/1.0"
	// maxBodyBytes 限制读取的响应正文；额度响应只有几百字节。
	maxBodyBytes = 1 << 20
	// maxSnippetBytes 是错误文本里最多带出的上游正文字节数。
	maxSnippetBytes = 200
)

// Window 是套餐的一个额度窗口。
type Window struct {
	Type       string    // 上游 type，如 "TOKENS_LIMIT" / "TIME_LIMIT"
	Unit       int       // 上游 unit 原值
	Number     int       // 上游 number 原值
	Name       string    // 稳定的短名，如 "5h"、"1w"、"1mo"（用于前端做 key；同一响应内唯一，重复时追加序号）
	Label      string    // 展示名，如 "5 小时窗口"
	Percentage *float64  // 已用百分比 0-100；上游未给出时为 nil（未知）
	Total      *float64  // 窗口总额（上游给 units/total 时才填；否则 nil）
	ResetsAt   time.Time // 本窗口重置时间；上游未给或为 0 时为零值
}

// Quota 是一次额度读取的结果。Windows 无窗口时是空切片而不是 nil，方便直接
// 序列化给管理面。
type Quota struct {
	Provider  string   // 调用方传入的 provider 名，原样带回
	Plan      string   // 上游 level，如 "pro"；可能为空
	Windows   []Window // 按上游顺序
	FetchedAt time.Time
}

// FetchZhipu 用 apiKey 查询智谱套餐当前的额度窗口。baseURL 是 provider 的
// base URL，只用其 scheme 和 host；providerName 原样放进 Quota.Provider。
//
// client 为 nil 时用带 DefaultTimeout 的默认客户端。调用方自带的 client 往往
// 没设 Timeout，所以 ctx 没有 deadline 时再补一个 DefaultTimeout，保证请求
// 不会挂死。非 200 的错误带状态码和至多 200 字节的上游正文。
func FetchZhipu(ctx context.Context, client *http.Client, apiKey, providerName, baseURL string) (Quota, error) {
	return fetchZhipu(ctx, client, apiKey, providerName, baseURL, DefaultTimeout)
}

// fetchZhipu 与 FetchZhipu 相同，只是时限可调：测试据此不必真等 10 秒。
func fetchZhipu(ctx context.Context, client *http.Client, apiKey, providerName, baseURL string, timeout time.Duration) (Quota, error) {
	// 首尾空白是配置事故，传输层写 header 时本来也会去掉；统一用修剪后的值，
	// 后面按 key 清洗错误文本才不会漏。
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		// 没有 key 就不发请求：智谱对匿名请求的回答说明不了任何套餐状态。
		return Quota{}, errors.New("planquota: API key is empty")
	}
	endpoint, err := zhipuQuotaURL(baseURL)
	if err != nil {
		return Quota{}, err
	}
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	ctx, cancel := boundedContext(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Quota{}, redact(err, apiKey)
	}
	// 智谱这里要裸 key，不是 "Bearer <key>"。
	req.Header.Set("Authorization", apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return Quota{}, redact(fmt.Errorf("planquota: fetch quota: %w", err), apiKey)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// 多读 1 字节只为知道正文是否被截断。
		head, _ := io.ReadAll(io.LimitReader(resp.Body, maxSnippetBytes+1))
		return Quota{}, redact(statusError(resp.StatusCode, head), apiKey)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return Quota{}, redact(fmt.Errorf("planquota: read quota response: %w", err), apiKey)
	}
	if len(body) > maxBodyBytes {
		return Quota{}, fmt.Errorf("planquota: quota response exceeds %d bytes", maxBodyBytes)
	}
	plan, windows, err := ParseZhipu(body)
	if err != nil {
		return Quota{}, redact(err, apiKey)
	}
	return Quota{Provider: providerName, Plan: plan, Windows: windows, FetchedAt: time.Now().UTC()}, nil
}

// zhipuQuotaURL 由 provider 的 base URL 推出智谱额度接口地址。只取 scheme 和
// host：同一个 key 的 base URL 可能写成根地址，也可能是完整的 chat/completions
// 端点，额度接口始终在根路径下。
func zhipuQuotaURL(baseURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		// url.Parse 的错误会原样带回整段输入，而 base URL 里可能内嵌 userinfo，
		// 只保留失败原因。
		var parseErr *url.Error
		if errors.As(err, &parseErr) {
			err = parseErr.Err
		}
		return "", fmt.Errorf("planquota: invalid base URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("planquota: base URL must be an http(s) URL with a host")
	}
	root := url.URL{Scheme: u.Scheme, Host: strings.ToLower(u.Host)}
	return root.String() + zhipuQuotaPath, nil
}

// boundedContext 在 ctx 没有 deadline 时补一个 timeout。已有的 deadline 原样
// 保留，不替调用方缩短或延长。
func boundedContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

// statusError 生成非 200 的错误：带状态码和正文摘要，正文为空时不加冒号。
func statusError(status int, body []byte) error {
	if text := snippet(body); text != "" {
		return fmt.Errorf("planquota: quota endpoint returned HTTP %d: %s", status, text)
	}
	return fmt.Errorf("planquota: quota endpoint returned HTTP %d", status)
}

// snippet 返回正文开头的单行摘要，至多 maxSnippetBytes 字节。截断落在完整的
// UTF-8 字符边界上（上游报错多为中文），换行压成空格，错误才能稳定地单行落日志。
func snippet(body []byte) string {
	truncated := len(body) > maxSnippetBytes
	if truncated {
		cut := maxSnippetBytes
		for cut > maxSnippetBytes-utf8.UTFMax && !utf8.RuneStart(body[cut]) {
			cut--
		}
		body = body[:cut]
	}
	text := strings.Join(strings.Fields(string(body)), " ")
	if truncated && text != "" {
		text += "…"
	}
	return text
}

// redact 把错误文本里出现的 API key 换成占位符。上游的报错可能回显 key
// （"invalid api key: …"），而这些错误会进运行日志和 Admin API。
func redact(err error, apiKey string) error {
	if err == nil || apiKey == "" {
		return err
	}
	text := err.Error()
	if !strings.Contains(text, apiKey) {
		return err
	}
	return &redactedError{err: err, text: strings.ReplaceAll(text, apiKey, "[redacted]")}
}

// redactedError 只替换展示文本并用 Unwrap 保留原错误，调用方仍能用 errors.Is
// 判断超时、取消等原因。
type redactedError struct {
	err  error
	text string
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.err }
