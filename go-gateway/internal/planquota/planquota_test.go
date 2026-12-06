package planquota

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testKey 是只用于测试的假 key，外形仿照智谱 key。本文件的用例只访问 httptest
// 服务器，从不触达真实网络。
const testKey = "0123456789abcdef0123456789abcdef.TestKeyOnly"

// roundTripFunc 让用例替换传输层，不必起服务器。
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// quotaServer 起一个只回指定状态码和正文的服务器。
func quotaServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// assertNoKey 失败时只报告事实，不把 key 的值打印出来。
func assertNoKey(t *testing.T, name string, err error) {
	t.Helper()
	if strings.Contains(err.Error(), testKey) {
		t.Errorf("%s: error text contains the API key", name)
	}
}

// assertEmptyQuota 要求出错时不带回半截结果。
func assertEmptyQuota(t *testing.T, name string, q Quota) {
	t.Helper()
	if q.Provider != "" || q.Plan != "" || len(q.Windows) != 0 || !q.FetchedAt.IsZero() {
		t.Errorf("%s: got quota %+v alongside an error", name, q)
	}
}

func TestZhipuQuotaURL(t *testing.T) {
	const want = "https://open.bigmodel.cn/api/monitor/usage/quota/limit"
	cases := []struct {
		name string
		base string
		want string
	}{
		{"full endpoint", "https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", want},
		{"version path", "https://open.bigmodel.cn/api/coding/paas/v4", want},
		{"no path", "https://open.bigmodel.cn", want},
		{"trailing slash", "https://open.bigmodel.cn/", want},
		{"query and fragment", "https://open.bigmodel.cn/api/paas/v4?api-version=4#top", want},
		{"surrounding whitespace", "  https://open.bigmodel.cn/api/coding/paas/v4/chat/completions\n", want},
		{"uppercase host and scheme", "HTTPS://OPEN.BigModel.CN/api/coding/paas/v4", want},
		{"userinfo is not carried along", "https://user:pass@open.bigmodel.cn/api/coding/paas/v4", want},
		{"port is kept", "https://open.bigmodel.cn:8443/api/coding/paas/v4", "https://open.bigmodel.cn:8443/api/monitor/usage/quota/limit"},
		{"ipv6 host with port", "http://[::1]:9000/v1", "http://[::1]:9000/api/monitor/usage/quota/limit"},
		{"z.ai", "https://api.z.ai/api/coding/paas/v4/chat/completions", "https://api.z.ai/api/monitor/usage/quota/limit"},
	}
	for _, tc := range cases {
		got, err := zhipuQuotaURL(tc.base)
		if err != nil {
			t.Errorf("%s: unexpected error %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	invalid := []struct {
		name string
		base string
	}{
		{"empty", ""},
		{"blank", "  \n"},
		{"no scheme", "open.bigmodel.cn/api/coding/paas/v4"},
		{"scheme-less with port", "open.bigmodel.cn:443/api/coding/paas/v4"},
		{"unsupported scheme", "ftp://open.bigmodel.cn"},
		{"no host", "https://"},
		{"no host with path", "https:///api/coding/paas/v4"},
		{"unterminated ipv6 literal", "http://[::1"},
		{"space in host", "https://exa mple.com"},
		{"missing scheme", "://open.bigmodel.cn"},
	}
	for _, tc := range invalid {
		if got, err := zhipuQuotaURL(tc.base); err == nil {
			t.Errorf("%s: err = nil for %q, got %q", tc.name, tc.base, got)
		}
	}
}

// base URL 里可能内嵌 userinfo，解析失败的错误不能把整段输入回显出来。
func TestZhipuQuotaURLErrorDoesNotEchoInput(t *testing.T) {
	_, err := zhipuQuotaURL("https://user:secret-value@[::1")
	if err == nil {
		t.Fatal("err = nil for an invalid base URL")
	}
	if strings.Contains(err.Error(), "secret-value") {
		t.Errorf("error text echoes the base URL: %q", err)
	}
}

func TestFetchZhipuRequest(t *testing.T) {
	body := sampleBody(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if r.URL.Path != "/api/monitor/usage/quota/limit" || r.URL.RawQuery != "" {
			t.Errorf("requested %q, want the bare quota path", r.URL.RequestURI())
		}
		auth := r.Header.Get("Authorization")
		// 智谱要裸 key：不带 "Bearer " 前缀。
		if auth != testKey {
			t.Errorf("Authorization is not the bare key (has Bearer prefix: %t, length %d)", strings.HasPrefix(auth, "Bearer "), len(auth))
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "go-llm-gateway/1.0" {
			t.Errorf("User-Agent = %q", got)
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	cases := []struct {
		name    string
		client  *http.Client
		key     string
		baseURL string
	}{
		{"full endpoint", srv.Client(), testKey, srv.URL + "/api/coding/paas/v4/chat/completions"},
		{"trailing slash", srv.Client(), testKey, srv.URL + "/"},
		{"nil client", nil, testKey, srv.URL},
		{"key with surrounding whitespace", srv.Client(), "  " + testKey + "\n", srv.URL + "/api/coding/paas/v4"},
	}
	for _, tc := range cases {
		before := time.Now()
		q, err := FetchZhipu(context.Background(), tc.client, tc.key, "glm-main", tc.baseURL)
		after := time.Now()
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if q.Provider != "glm-main" || q.Plan != "pro" || len(q.Windows) != 3 {
			t.Errorf("%s: got provider %q, plan %q, %d windows", tc.name, q.Provider, q.Plan, len(q.Windows))
			continue
		}
		if names := q.Windows[0].Name + "," + q.Windows[1].Name + "," + q.Windows[2].Name; names != "5h,1w,1mo" {
			t.Errorf("%s: window names = %q", tc.name, names)
		}
		if q.FetchedAt.Before(before) || q.FetchedAt.After(after) || q.FetchedAt.Location() != time.UTC {
			t.Errorf("%s: FetchedAt = %v, want a UTC time between %v and %v", tc.name, q.FetchedAt, before, after)
		}
	}
}

// 成功但没有窗口不报错：参考实现把它视作“key 不在套餐上”，团队 key 也可能是
// 这种形状，由调用方解释。
func TestFetchZhipuNoWindowsIsNotAnError(t *testing.T) {
	srv := quotaServer(t, http.StatusOK, `{"success":true,"data":{"level":"","limits":[]}}`)
	q, err := FetchZhipu(context.Background(), srv.Client(), testKey, "glm-main", srv.URL)
	if err != nil {
		t.Fatalf("FetchZhipu: %v", err)
	}
	if q.Provider != "glm-main" || q.Plan != "" || q.Windows == nil || len(q.Windows) != 0 {
		t.Errorf("got provider %q, plan %q, windows %v", q.Provider, q.Plan, q.Windows)
	}
}

func TestFetchZhipuStatusErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		wantIn []string
	}{
		{"unauthorized with json body", http.StatusUnauthorized, `{"error":{"message":"invalid api key"}}`, []string{"401", `invalid api key`}},
		{"forbidden", http.StatusForbidden, `{"error":{"message":"forbidden"}}`, []string{"403", "forbidden"}},
		{"rate limited", http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`, []string{"429", "rate limited"}},
		{"server error with html body", http.StatusInternalServerError, "<html><body>upstream crashed</body></html>", []string{"500", "upstream crashed"}},
		{"empty body", http.StatusBadGateway, "", []string{"502"}},
		{"no content is not a plan", http.StatusNoContent, "", []string{"204"}},
		{"redirect without target", http.StatusFound, "", []string{"302"}},
	}
	for _, tc := range cases {
		srv := quotaServer(t, tc.status, tc.body)
		q, err := FetchZhipu(context.Background(), srv.Client(), testKey, "glm-main", srv.URL)
		if err == nil {
			t.Errorf("%s: err = nil, quota = %+v", tc.name, q)
			continue
		}
		assertEmptyQuota(t, tc.name, q)
		for _, want := range tc.wantIn {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not contain %q", tc.name, err, want)
			}
		}
		assertNoKey(t, tc.name, err)
	}
}

func TestFetchZhipuStatusErrorBodyIsBounded(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"ascii body is cut at 200 bytes", strings.Repeat("x", 500), strings.Repeat("x", 200) + "…"},
		// 200 字节装得下 66 个三字节的汉字，第 67 个不能被切成半个。
		{"cjk body is cut on a character boundary", strings.Repeat("错", 200), strings.Repeat("错", 66) + "…"},
		{"multiline body is kept on one line", "line one\nline two\r\n\t line three  ", "line one line two line three"},
	}
	for _, tc := range cases {
		srv := quotaServer(t, http.StatusInternalServerError, tc.body)
		_, err := FetchZhipu(context.Background(), srv.Client(), testKey, "glm-main", srv.URL)
		if err == nil {
			t.Errorf("%s: err = nil", tc.name)
			continue
		}
		if !strings.HasSuffix(err.Error(), "500: "+tc.want) {
			t.Errorf("%s: error %q does not end with %q", tc.name, err, "500: "+tc.want)
		}
	}
}

func TestFetchZhipuNeverEchoesKey(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		wantIn []string
	}{
		{"error body echoes the key", http.StatusUnauthorized, `{"error":{"message":"invalid api key: ` + testKey + `"}}`, []string{"401", "invalid api key: [redacted]"}},
		{"refusal envelope echoes the key", http.StatusOK, `{"code":1000,"msg":"非法的 key：` + testKey + `","success":false}`, []string{"1000", "[redacted]"}},
		{"plain text body echoes the key", http.StatusInternalServerError, "bad key " + testKey, []string{"500", "bad key [redacted]"}},
		{"malformed body echoes the key", http.StatusOK, `not json ` + testKey, []string{"decode"}},
	}
	for _, tc := range cases {
		srv := quotaServer(t, tc.status, tc.body)
		q, err := FetchZhipu(context.Background(), srv.Client(), testKey, "glm-main", srv.URL)
		if err == nil {
			t.Errorf("%s: err = nil, quota = %+v", tc.name, q)
			continue
		}
		for _, want := range tc.wantIn {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not contain %q", tc.name, err, want)
			}
		}
		assertNoKey(t, tc.name, err)
	}
}

// 调用方的传输层可能把请求头原样写进错误；清洗文本的同时要保住错误链。
func TestFetchZhipuRedactsTransportErrorAndKeepsCause(t *testing.T) {
	cause := errors.New("transport exploded")
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("%w, header %q", cause, r.Header.Get("Authorization"))
	})}
	_, err := FetchZhipu(context.Background(), client, testKey, "glm-main", "https://open.bigmodel.cn/api/coding/paas/v4")
	if err == nil {
		t.Fatal("err = nil")
	}
	assertNoKey(t, "transport error", err)
	if !errors.Is(err, cause) {
		t.Errorf("error chain lost the cause: %v", err)
	}
	if !strings.Contains(err.Error(), "transport exploded") {
		t.Errorf("error %q lost the upstream words", err)
	}
}

func TestFetchZhipuBodyLimit(t *testing.T) {
	sample := sampleBody(t)
	// JSON 之后的空白仍然合法：正好 1 MiB 的正文应当被完整读取。
	atLimit := string(sample) + strings.Repeat(" ", maxBodyBytes-len(sample))
	if len(atLimit) != maxBodyBytes {
		t.Fatalf("fixture is %d bytes, want %d", len(atLimit), maxBodyBytes)
	}
	ok := quotaServer(t, http.StatusOK, atLimit)
	q, err := FetchZhipu(context.Background(), ok.Client(), testKey, "glm-main", ok.URL)
	if err != nil || len(q.Windows) != 3 {
		t.Errorf("body of exactly %d bytes: %d windows, err %v", maxBodyBytes, len(q.Windows), err)
	}

	over := quotaServer(t, http.StatusOK, atLimit+" ")
	_, err = FetchZhipu(context.Background(), over.Client(), testKey, "glm-main", over.URL)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("body over %d bytes: err %v", maxBodyBytes, err)
	}
	assertNoKey(t, "oversized body", err)
}

func TestFetchZhipuMakesNoRequestWithoutKeyOrURL(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("must not be called")
	})}
	cases := []struct {
		name    string
		key     string
		baseURL string
	}{
		{"empty key", "", "https://open.bigmodel.cn"},
		{"blank key", " \t\n", "https://open.bigmodel.cn"},
		{"invalid base URL", testKey, "open.bigmodel.cn/api/coding/paas/v4"},
		{"base URL without a host", testKey, "https://"},
	}
	for _, tc := range cases {
		q, err := FetchZhipu(context.Background(), client, tc.key, "glm-main", tc.baseURL)
		if err == nil {
			t.Errorf("%s: err = nil, quota = %+v", tc.name, q)
			continue
		}
		assertEmptyQuota(t, tc.name, q)
		assertNoKey(t, tc.name, err)
	}
	if calls != 0 {
		t.Errorf("transport was called %d times, want 0", calls)
	}
}

func TestFetchZhipuConnectionFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	baseURL := srv.URL
	srv.Close()

	_, err := FetchZhipu(context.Background(), nil, testKey, "glm-main", baseURL)
	if err == nil {
		t.Fatal("err = nil for a closed server")
	}
	if !strings.Contains(err.Error(), "fetch quota") {
		t.Errorf("error %q does not name the failing step", err)
	}
	assertNoKey(t, "connection failure", err)
}

func TestFetchZhipuBoundsDeadline(t *testing.T) {
	body := sampleBody(t)
	seen := make(chan time.Time, 4)
	// 请求的 deadline 只存在于客户端一侧，服务器看不到，所以在传输层观察。
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		deadline, _ := r.Context().Deadline()
		seen <- deadline
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
	})}
	const base = "https://open.bigmodel.cn/api/coding/paas/v4"

	// 时限取得远大于用例耗时：请求里的 deadline 落在“前后时刻 + timeout”之间，
	// 就说明确实补上了。
	expectAdded := func(name string, timeout time.Duration, fetch func() error) {
		t.Helper()
		before := time.Now()
		if err := fetch(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		after := time.Now()
		select {
		case deadline := <-seen:
			if deadline.Before(before.Add(timeout)) || deadline.After(after.Add(timeout)) {
				t.Errorf("%s: request deadline %v is not within %v..%v", name, deadline, before.Add(timeout), after.Add(timeout))
			}
		default:
			t.Errorf("%s: request context carries no deadline", name)
		}
	}
	expectAdded("client without timeout", time.Hour, func() error {
		_, err := fetchZhipu(context.Background(), client, testKey, "glm-main", base, time.Hour)
		return err
	})
	expectAdded("FetchZhipu uses DefaultTimeout", DefaultTimeout, func() error {
		_, err := FetchZhipu(context.Background(), client, testKey, "glm-main", base)
		return err
	})

	// 调用方自己给了 deadline 就原样沿用，不替换也不缩短。
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	want, _ := ctx.Deadline()
	if _, err := FetchZhipu(ctx, client, testKey, "glm-main", base); err != nil {
		t.Fatalf("FetchZhipu: %v", err)
	}
	select {
	case deadline := <-seen:
		if !deadline.Equal(want) {
			t.Errorf("request deadline %v, want the caller's %v", deadline, want)
		}
	default:
		t.Error("request context carries no deadline")
	}
}

// 上游一直不回应时请求必须自己结束。处理函数阻塞到客户端放弃为止，测试把时限
// 调到几十毫秒，不必真等 DefaultTimeout。
func TestFetchZhipuTimesOutInsteadOfHanging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	const timeout = 50 * time.Millisecond
	cases := []struct {
		name   string
		client *http.Client
	}{
		{"nil client", nil},
		{"client without timeout", &http.Client{}},
	}
	for _, tc := range cases {
		start := time.Now()
		_, err := fetchZhipu(context.Background(), tc.client, testKey, "glm-main", srv.URL, timeout)
		elapsed := time.Since(start)
		if err == nil {
			t.Errorf("%s: err = nil against a server that never answers", tc.name)
			continue
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: err = %v, want a deadline error", tc.name, err)
		}
		if elapsed < timeout || elapsed > 5*time.Second {
			t.Errorf("%s: returned after %v, want about %v", tc.name, elapsed, timeout)
		}
		assertNoKey(t, tc.name, err)
	}
}

func TestSnippet(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"empty", "", ""},
		{"only whitespace", " \n ", ""},
		{"short", `{"error":"bad"}`, `{"error":"bad"}`},
		{"exactly the limit", strings.Repeat("a", maxSnippetBytes), strings.Repeat("a", maxSnippetBytes)},
		{"ascii cut", strings.Repeat("a", maxSnippetBytes+1), strings.Repeat("a", maxSnippetBytes) + "…"},
		{"cjk cut", strings.Repeat("错", 100), strings.Repeat("错", 66) + "…"},
		{"multiline collapsed", "line one\n\tline two\r\n line three  ", "line one line two line three"},
	}
	for _, tc := range cases {
		if got := snippet([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: snippet = %q, want %q", tc.name, got, tc.want)
		}
	}
}
