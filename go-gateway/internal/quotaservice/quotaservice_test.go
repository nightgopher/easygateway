package quotaservice

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nightgopher/easygateway/internal/planquota"
)

func TestIsZhipuPlanURL(t *testing.T) {
	cases := map[string]bool{
		"https://open.bigmodel.cn/api/coding/paas/v4/chat/completions": true,
		"https://api.z.ai/api/coding/paas/v4":                          true,
		"https://OPEN.BIGMODEL.CN/api/coding/paas/v4":                  true,
		"https://open.bigmodel.cn/api/paas/v4/chat/completions":        false,
		"https://api.openai.com/v1/chat/completions":                   false,
		"https://open.bigmodel.cn.evil.invalid/api/coding/paas/v4":     false,
		"not a url": false,
		"":          false,
	}
	for raw, want := range cases {
		if got := IsZhipuPlanURL(raw); got != want {
			t.Fatalf("IsZhipuPlanURL(%q) = %v, want %v", raw, got, want)
		}
	}
}

func fixedSources() []Source {
	return []Source{
		{Name: "glm", BaseURL: "https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", APIKey: "key-glm", Proxy: "direct"},
		{Name: "broken", BaseURL: "https://api.z.ai/api/coding/paas/v4", APIKey: "key-broken"},
		{Name: "keyless", BaseURL: "https://open.bigmodel.cn/api/coding/paas/v4", APIKey: "  "},
	}
}

func TestRefreshCollectsSourcesAndIsolatesFailures(t *testing.T) {
	pct := 37.5
	reset := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var seen []Source
	service := New(func(context.Context) []Source { return fixedSources() },
		WithLogger(log.New(io.Discard, "", 0)),
		WithFetch(func(_ context.Context, source Source) (planquota.Quota, error) {
			mu.Lock()
			seen = append(seen, source)
			mu.Unlock()
			switch source.Name {
			case "glm":
				return planquota.Quota{
					Provider: source.Name, Plan: "pro", FetchedAt: reset,
					Windows: []planquota.Window{
						{Name: "5h", Label: "5 小时窗口", Percentage: &pct, ResetsAt: reset},
						{Name: "1w", Label: "每周窗口"},
					},
				}, nil
			default:
				return planquota.Quota{}, errors.New("upstream said no")
			}
		}))

	entries := service.Refresh(context.Background())
	if len(entries) != 3 {
		t.Fatalf("entries = %+v", entries)
	}
	// 按名字排序；没有 key 的来源不发请求，直接记为错误。
	if entries[0].Provider != "broken" || entries[0].Error == "" || len(entries[0].Windows) != 0 {
		t.Fatalf("failed source = %+v", entries[0])
	}
	if entries[1].Provider != "glm" || entries[1].Error != "" || entries[1].Plan != "pro" || len(entries[1].Windows) != 2 {
		t.Fatalf("healthy source = %+v", entries[1])
	}
	if entries[2].Provider != "keyless" || !strings.Contains(entries[2].Error, "API key") {
		t.Fatalf("keyless source = %+v", entries[2])
	}
	mu.Lock()
	fetched := len(seen)
	mu.Unlock()
	if fetched != 2 {
		t.Fatalf("fetch called %d times, want 2 (the keyless source must not be requested)", fetched)
	}

	// JSON 形状：未知占比是 null，不是 0；重置时间是 RFC3339。
	encoded, err := json.Marshal(entries[1])
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Windows []map[string]json.RawMessage `json:"windows"`
	}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatal(err)
	}
	if string(payload.Windows[0]["percentage"]) != "37.5" || string(payload.Windows[1]["percentage"]) != "null" {
		t.Fatalf("percentage encoding changed meaning: %s", encoded)
	}
	if _, ok := payload.Windows[1]["resets_at"]; ok {
		t.Fatalf("zero reset time should be omitted: %s", encoded)
	}

	// Entries 返回副本，调用方改动不影响缓存。
	entries[1].Provider = "tampered"
	if got := service.Entries()[1].Provider; got != "glm" {
		t.Fatalf("Entries() is not a copy: %q", got)
	}
	status := service.Status()
	if status.IntervalSeconds != int(DefaultInterval/time.Second) || status.LastRefreshAt == nil || status.NextRefreshAt == nil {
		t.Fatalf("status = %+v", status)
	}
}

func TestRefreshIsolatesPanic(t *testing.T) {
	service := New(func(context.Context) []Source {
		return []Source{{Name: "panics", APIKey: "k"}, {Name: "fine", APIKey: "k"}}
	}, WithLogger(log.New(io.Discard, "", 0)), WithFetch(func(_ context.Context, source Source) (planquota.Quota, error) {
		if source.Name == "panics" {
			panic("boom")
		}
		return planquota.Quota{Provider: source.Name}, nil
	}))
	entries := service.Refresh(context.Background())
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].Provider != "fine" || entries[0].Error != "" {
		t.Fatalf("healthy source affected by another source's panic: %+v", entries[0])
	}
	if !strings.Contains(entries[1].Error, "panicked") {
		t.Fatalf("panic not reported on its own entry: %+v", entries[1])
	}
}

func TestRunRefreshesOnIntervalAndStopsWithContext(t *testing.T) {
	var calls atomic.Int32
	service := New(func(context.Context) []Source { return []Source{{Name: "glm", APIKey: "k"}} },
		WithLogger(log.New(io.Discard, "", 0)),
		WithInterval(20*time.Millisecond),
		WithFetch(func(context.Context, Source) (planquota.Quota, error) {
			calls.Add(1)
			return planquota.Quota{Provider: "glm"}, nil
		}))
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		service.Run(ctx, 10*time.Millisecond)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("Run refreshed %d times, want at least 2", got)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after the context was cancelled")
	}
	settled := calls.Load()
	time.Sleep(80 * time.Millisecond)
	if got := calls.Load(); got != settled {
		t.Fatalf("Run kept refreshing after cancel: %d -> %d", settled, got)
	}
}

// defaultFetch 要走 provider 的出口声明，并把请求打到 base URL 的根上。
func TestDefaultFetchUsesProviderTransportAndRootEndpoint(t *testing.T) {
	var gotPath, gotAuth string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		mu.Unlock()
		io.WriteString(w, `{"success":true,"data":{"level":"pro","limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":12,"nextResetTime":1758800000000}]}}`)
	}))
	defer upstream.Close()
	quota, err := defaultFetch(context.Background(), Source{
		Name: "glm", BaseURL: upstream.URL + "/api/coding/paas/v4/chat/completions", APIKey: "the-key", Proxy: "direct",
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	path, auth := gotPath, gotAuth
	mu.Unlock()
	if path != "/api/monitor/usage/quota/limit" {
		t.Fatalf("request path = %q", path)
	}
	if auth != "the-key" {
		t.Fatalf("Authorization = %q, want the bare key", auth)
	}
	if quota.Plan != "pro" || len(quota.Windows) != 1 || quota.Windows[0].Name != "5h" {
		t.Fatalf("quota = %+v", quota)
	}
}

// 首轮刷新之前 Entries 给出每个来源的占位条目：管理面能显示「尚未读取」，而不是
// 因为列表为空把整块藏起来，让人以为没配置套餐。
func TestEntriesBeforeFirstRefreshArePlaceholders(t *testing.T) {
	var fetches atomic.Int32
	service := New(func(context.Context) []Source { return fixedSources() },
		WithFetch(func(context.Context, Source) (planquota.Quota, error) {
			fetches.Add(1)
			return planquota.Quota{}, nil
		}))
	entries := service.Entries()
	if fetches.Load() != 0 || len(entries) != 3 {
		t.Fatalf("entries = %+v fetches = %d", entries, fetches.Load())
	}
	for i, name := range []string{"broken", "glm", "keyless"} {
		entry := entries[i]
		if entry.Provider != name || !entry.FetchedAt.IsZero() || entry.Windows == nil || len(entry.Windows) != 0 || entry.Error != "" {
			t.Fatalf("entry %d = %+v", i, entry)
		}
	}
	// 占位条目是每次新建的副本，调用方改不动它。
	entries[0].Provider = "changed"
	if service.Entries()[0].Provider != "broken" {
		t.Fatal("placeholder entries leak between calls")
	}
	// 刷新之后换成真实结果。
	service.Refresh(context.Background())
	got := service.Entries()
	if len(got) != 3 || got[0].Provider != "broken" || got[1].FetchedAt.IsZero() {
		t.Fatalf("entries after refresh = %+v", got)
	}
}
