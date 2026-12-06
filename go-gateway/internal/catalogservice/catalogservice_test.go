package catalogservice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nightgopher/easygateway/internal/modelcatalog"
	"github.com/nightgopher/easygateway/internal/provider"
)

// 每个用例独占进程级的目录句柄。
func isolateCatalog(t *testing.T) {
	t.Helper()
	provider.SetModelCatalog(nil)
	t.Cleanup(func() { provider.SetModelCatalog(nil) })
}

func newService(t *testing.T, mutate func(*Options)) (*Service, Options) {
	t.Helper()
	opts := Options{CachePath: filepath.Join(t.TempDir(), "models-dev.json"), Logger: nil}
	if mutate != nil {
		mutate(&opts)
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return s, opts
}

// serveCatalog 起一个返回 body 的目录服务端，并统计请求次数。
func serveCatalog(t *testing.T, body string, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

const tinyCatalog = `{"alpha":{"api":"https://api.alpha.example/v1","models":{"a-1":{"tool_call":true,"modalities":{"input":["text","image"]},"limit":{"context":200000,"output":8000},"cost":{"input":1,"output":2,"cache_read":0.1,"cache_write":0}}}}}`

func writeCache(t *testing.T, path, body string, fetchedAt time.Time) {
	t.Helper()
	if err := modelcatalog.SaveFile(path, []byte(body), fetchedAt); err != nil {
		t.Fatal(err)
	}
}

func TestLoadTakesFresherOfCacheAndEmbedded(t *testing.T) {
	isolateCatalog(t)
	embeddedAt, err := time.Parse(time.RFC3339, modelcatalog.BuiltinFetchedAt)
	if err != nil {
		t.Fatal(err)
	}

	// 缓存比内嵌快照旧：用内嵌的。
	s, opts := newService(t, nil)
	writeCache(t, opts.CachePath, tinyCatalog, embeddedAt.Add(-48*time.Hour))
	info, err := s.Load()
	if err != nil || info.Source != "embedded" {
		t.Fatalf("stale cache should lose to the embedded snapshot: %+v %v", info, err)
	}
	if report := provider.ModelCatalogReport(&provider.ProvidersConfig{}); !report.Enabled || report.Source != "embedded" {
		t.Fatalf("catalog not handed to the provider layer: %+v", report)
	}

	// 缓存比内嵌快照新：用缓存的，目录随之替换。
	writeCache(t, opts.CachePath, tinyCatalog, embeddedAt.Add(time.Hour))
	info, err = s.Load()
	if err != nil || info.Source != "file" || info.Providers != 1 || info.Models != 1 {
		t.Fatalf("fresh cache should win: %+v %v", info, err)
	}
	cfg, err := provider.ParseProvidersConfig([]byte(`
providers:
  - name: alpha
    type: openai
    url: https://api.alpha.example/v1/chat/completions
    allow_no_key: true
    models:
      - id: a-1
`))
	if err != nil {
		t.Fatal(err)
	}
	m := cfg.Providers[0].Models[0]
	if m.Pricing == nil || m.Pricing.InputPerM != 1 || m.MaxInputTokens != 200000 || strings.Join(m.Capabilities, ",") != "text,streaming,vision,tool_calling" {
		t.Fatalf("config was not filled from the loaded catalog: %+v", m)
	}

	// 没有缓存也没有可用目录时停用补全，并把错误交出去。
	empty, _ := newService(t, func(o *Options) { o.CachePath = "" })
	if info, err := empty.Load(); err != nil || info.Source != "embedded" {
		t.Fatalf("without a cache the embedded snapshot is used: %+v %v", info, err)
	}
}

func TestRefreshFetchesSavesAndApplies(t *testing.T) {
	isolateCatalog(t)
	srv, hits := serveCatalog(t, tinyCatalog, http.StatusOK)
	var applied []modelcatalog.SourceInfo
	s, opts := newService(t, func(o *Options) {
		o.FetchURL = srv.URL
		o.AfterRefresh = func(info modelcatalog.SourceInfo) { applied = append(applied, info) }
	})
	if _, err := s.Load(); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(opts.CachePath)

	started := time.Now().UTC()
	info, err := s.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.Source != "file" || info.FetchedAt.Before(started.Truncate(time.Second)) || info.Providers != 1 {
		t.Fatalf("refresh result = %+v", info)
	}
	if after, _ := os.Stat(opts.CachePath); before != nil && after == nil {
		t.Fatal("cache file was not written")
	}
	// 手动刷新不触发 AfterRefresh：重新加载由调用方（管理接口）负责，免得刷新
	// 一次重载两次。
	if hits.Load() != 1 || len(applied) != 0 {
		t.Fatalf("fetches=%d after-refresh calls=%+v", hits.Load(), applied)
	}
	if got := s.Info(); got.Source != "file" || !got.FetchedAt.Equal(info.FetchedAt) {
		t.Fatalf("service kept the old catalog: %+v", got)
	}
	if report := provider.ModelCatalogReport(&provider.ProvidersConfig{}); report.Source != "file" || report.Providers != 1 {
		t.Fatalf("provider layer kept the old catalog: %+v", report)
	}
}

func TestRefreshFailureKeepsCurrentCatalog(t *testing.T) {
	isolateCatalog(t)
	var applied atomic.Int32
	newLoaded := func(t *testing.T, body string, status int) (*Service, *atomic.Int32) {
		srv, hits := serveCatalog(t, body, status)
		s, _ := newService(t, func(o *Options) {
			o.FetchURL = srv.URL
			o.AfterRefresh = func(modelcatalog.SourceInfo) { applied.Add(1) }
		})
		if _, err := s.Load(); err != nil {
			t.Fatal(err)
		}
		return s, hits
	}

	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"upstream error": {"nope", http.StatusInternalServerError},
		"invalid json":   {`{"alpha":`, http.StatusOK},
		"not an object":  {`[]`, http.StatusOK},
	} {
		s, _ := newLoaded(t, tc.body, tc.status)
		before := s.Info()
		if _, err := s.Refresh(context.Background()); err == nil {
			t.Fatalf("%s: refresh should fail", name)
		}
		if after := s.Info(); after.Source != before.Source || !after.FetchedAt.Equal(before.FetchedAt) {
			t.Fatalf("%s: catalog replaced by a bad one: %+v -> %+v", name, before, after)
		}
	}

	// 没有目录地址时刷新直接拒绝，不发请求。
	s, hits := newLoaded(t, tinyCatalog, http.StatusOK)
	s.fetchURL = ""
	if _, err := s.Refresh(context.Background()); !errors.Is(err, ErrRefreshDisabled) || hits.Load() != 0 {
		t.Fatalf("refresh without URL: err=%v hits=%d", err, hits.Load())
	}
	if applied.Load() != 0 {
		t.Fatalf("OnRefresh ran %d times for failed refreshes", applied.Load())
	}
}

func TestRefreshWithoutCachePathAdoptsFetchedCatalog(t *testing.T) {
	isolateCatalog(t)
	srv, _ := serveCatalog(t, tinyCatalog, http.StatusOK)
	s, _ := newService(t, func(o *Options) { o.CachePath = ""; o.FetchURL = srv.URL })
	info, err := s.Refresh(context.Background())
	if err != nil || info.Providers != 1 || s.Info().Providers != 1 {
		t.Fatalf("in-memory refresh: %+v %v", info, err)
	}
}

func TestRunRefreshesWhenStaleAndStopsWithContext(t *testing.T) {
	isolateCatalog(t)
	srv, hits := serveCatalog(t, tinyCatalog, http.StatusOK)
	// 内嵌快照早就在一个刷新周期之前：initialDelay 之后立刻刷新。
	var applied atomic.Int32
	s, _ := newService(t, func(o *Options) {
		o.FetchURL = srv.URL
		o.RefreshEvery = 50 * time.Millisecond
		o.AfterRefresh = func(modelcatalog.SourceInfo) { applied.Add(1) }
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		s.Run(ctx, 10*time.Millisecond)
		close(done)
	}()
	deadline := time.After(3 * time.Second)
	for hits.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("stale catalog was never refreshed")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop with its context")
	}
	// 后台刷新成功后通知调用方（例如让它重新加载配置）。
	if applied.Load() < 1 {
		t.Fatal("background refresh did not call AfterRefresh")
	}
}

func TestFirstDelaySkipsFreshCatalog(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s := &Service{refreshEvery: 24 * time.Hour}
	if got := s.firstDelay(time.Minute, now); got != time.Minute {
		t.Fatalf("without a catalog: %v, want the initial delay", got)
	}
	// Parse 出来的目录没有抓取时间，按「未知」处理：尽快刷新。
	unknown, err := modelcatalog.Parse([]byte(tinyCatalog))
	if err != nil {
		t.Fatal(err)
	}
	s.loaded = unknown
	if got := s.firstDelay(time.Minute, now); got != time.Minute {
		t.Fatalf("unknown fetch time: %v, want the initial delay", got)
	}
	// 缓存比内嵌快照新半小时，现在距抓取一小时：等到目录满一个刷新周期再刷新。
	// 时间以快照的真实抓取时间为基准，免得缓存反而输给内嵌快照。
	embeddedAt, err := time.Parse(time.RFC3339, modelcatalog.BuiltinFetchedAt)
	if err != nil {
		t.Fatal(err)
	}
	now = embeddedAt.Add(time.Hour)
	s, opts := newService(t, nil)
	writeCache(t, opts.CachePath, tinyCatalog, embeddedAt.Add(30*time.Minute))
	if _, err := s.Load(); err != nil {
		t.Fatal(err)
	}
	s.refreshEvery = 24 * time.Hour
	if got := s.firstDelay(time.Minute, now); got != 23*time.Hour+30*time.Minute {
		t.Fatalf("fresh catalog: %v, want one refresh cycle after its fetch", got)
	}
	// 首轮时机跟着抓取时间走：再过两小时去看，等待也相应缩短两小时。
	if got := s.firstDelay(time.Minute, now.Add(2*time.Hour)); got != 21*time.Hour+30*time.Minute {
		t.Fatalf("delay must follow the fetch time, not the clock: %v", got)
	}
	if got := s.firstDelay(time.Minute, now.Add(48*time.Hour)); got != time.Minute {
		t.Fatalf("stale catalog: %v, want the initial delay", got)
	}
}

func TestNewRejectsInvalidProxy(t *testing.T) {
	if _, err := New(Options{Proxy: "not a url"}); err == nil {
		t.Fatal("invalid proxy spec accepted")
	}
	if _, err := New(Options{Proxy: "direct"}); err != nil {
		t.Fatal(err)
	}
}
