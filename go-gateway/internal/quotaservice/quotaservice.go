// Package quotaservice 定期读取套餐的额度窗口，并把最近一次结果缓存在内存里。
//
// 读取走每个 provider 自己的出口声明（proxy）；单个来源失败只影响它自己的条目。
// 结果不落库：额度是时刻变化的观测值，管理面按需读取即可。
package quotaservice

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nightgopher/easygateway/internal/planquota"
	"github.com/nightgopher/easygateway/internal/provider"
	"github.com/nightgopher/easygateway/internal/safego"
)

// DefaultInterval 是两次额度刷新之间的默认间隔。
const DefaultInterval = 10 * time.Minute

// Source 是一个可查询套餐额度的 provider。
type Source struct {
	Name    string
	BaseURL string
	APIKey  string
	// Proxy 是 provider 的出口声明（"" / direct / 绝对 URL），与转发请求保持一致。
	Proxy string
}

// Fetch 读取一个来源的额度窗口。
type Fetch func(ctx context.Context, source Source) (planquota.Quota, error)

// Window 是一个额度窗口的展示数据。Percentage 为 nil 表示上游没有给出占比：
// 未知就是未知，不按 0 处理。
type Window struct {
	Name       string     `json:"name"`
	Label      string     `json:"label"`
	Percentage *float64   `json:"percentage"`
	Total      *float64   `json:"total,omitempty"`
	ResetsAt   *time.Time `json:"resets_at,omitempty"`
}

// Entry 是一个 provider 最近一次的额度读取结果。Error 非空表示这次读取失败，
// Windows 为空；Error 已由读取器脱敏，不含 API key。
type Entry struct {
	Provider  string    `json:"provider"`
	Plan      string    `json:"plan,omitempty"`
	Windows   []Window  `json:"windows"`
	FetchedAt time.Time `json:"fetched_at"`
	Error     string    `json:"error,omitempty"`
}

// Status 描述刷新节奏，供管理面展示「数据多久了、下次何时刷新」。
type Status struct {
	IntervalSeconds int        `json:"interval_seconds"`
	LastRefreshAt   *time.Time `json:"last_refresh_at,omitempty"`
	NextRefreshAt   *time.Time `json:"next_refresh_at,omitempty"`
}

// Service 缓存全部来源的额度读取结果。
type Service struct {
	mu       sync.RWMutex
	sources  func(context.Context) []Source
	fetch    Fetch
	logger   *log.Logger
	interval time.Duration
	entries  []Entry
	last     *time.Time
	next     *time.Time
}

// Option 配置 Service。
type Option func(*Service)

// WithInterval 设置刷新间隔。0 表示不在后台轮询，只响应手动刷新；负数按 0 处理。
func WithInterval(interval time.Duration) Option {
	return func(s *Service) {
		if interval < 0 {
			interval = 0
		}
		s.interval = interval
	}
}

// WithFetch 替换读取函数（测试用）。
func WithFetch(fetch Fetch) Option {
	return func(s *Service) {
		if fetch != nil {
			s.fetch = fetch
		}
	}
}

// WithLogger 设置记录 panic 用的日志器。
func WithLogger(logger *log.Logger) Option {
	return func(s *Service) { s.logger = logger }
}

// New 创建额度服务。sources 在每次刷新时调用，以跟随配置热加载。
func New(sources func(context.Context) []Source, opts ...Option) *Service {
	s := &Service{sources: sources, interval: DefaultInterval, fetch: defaultFetch}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// IsZhipuPlanURL 判断 provider 的上游地址是否属于 GLM Coding Plan：智谱与 Z.ai 的
// 套餐端点在 /api/coding/ 路径下，与按量计费的 /api/paas/ 区分。
func IsZhipuPlanURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host != "open.bigmodel.cn" && host != "api.z.ai" {
		return false
	}
	return strings.Contains(u.Path, "/api/coding/")
}

func defaultFetch(ctx context.Context, source Source) (planquota.Quota, error) {
	transport, err := provider.TransportWithProxy(source.Proxy)
	if err != nil {
		return planquota.Quota{}, err
	}
	return planquota.FetchZhipu(ctx, &http.Client{Transport: transport}, source.APIKey, source.Name, source.BaseURL)
}

func toEntry(quota planquota.Quota) Entry {
	entry := Entry{Provider: quota.Provider, Plan: quota.Plan, FetchedAt: quota.FetchedAt, Windows: []Window{}}
	for _, w := range quota.Windows {
		window := Window{Name: w.Name, Label: w.Label, Percentage: w.Percentage, Total: w.Total}
		if !w.ResetsAt.IsZero() {
			resetsAt := w.ResetsAt.UTC()
			window.ResetsAt = &resetsAt
		}
		entry.Windows = append(entry.Windows, window)
	}
	return entry
}

// Refresh 同步刷新全部来源并替换缓存。没有配置 key 的来源直接记为错误，不发请求。
// 单个来源的 panic 被隔离成该来源的错误条目，不影响其他来源。
func (s *Service) Refresh(ctx context.Context) []Entry {
	sources := s.sources(ctx)
	entries := make([]Entry, len(sources))
	var wg sync.WaitGroup
	for i, source := range sources {
		if strings.TrimSpace(source.APIKey) == "" {
			entries[i] = Entry{Provider: source.Name, FetchedAt: time.Now().UTC(), Error: "API key is not configured"}
			continue
		}
		index, current := i, source
		done := safego.GoErr(s.logger, "plan quota fetch", func() error {
			quota, err := s.fetch(ctx, current)
			if err != nil {
				entries[index] = Entry{Provider: current.Name, FetchedAt: time.Now().UTC(), Error: err.Error()}
				return nil
			}
			entry := toEntry(quota)
			// 条目归属于发起读取的来源：名字以配置为准，读取器没给抓取时间就记现在。
			entry.Provider = current.Name
			if entry.FetchedAt.IsZero() {
				entry.FetchedAt = time.Now().UTC()
			}
			entries[index] = entry
			return nil
		})
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := <-done; err != nil {
				entries[index] = Entry{Provider: current.Name, FetchedAt: time.Now().UTC(), Error: err.Error()}
			}
		}()
	}
	wg.Wait()
	sort.SliceStable(entries, func(a, b int) bool { return entries[a].Provider < entries[b].Provider })
	now := time.Now().UTC()
	var next *time.Time
	if s.interval > 0 {
		at := now.Add(s.interval)
		next = &at
	}
	s.mu.Lock()
	// 存一份副本：Refresh 把切片交给了调用方，调用方改动它不能影响缓存。
	s.entries, s.last, s.next = append([]Entry(nil), entries...), &now, next
	s.mu.Unlock()
	return entries
}

// Run 在 initialDelay 之后开始刷新，此后按固定间隔刷新，直到 ctx 结束。首轮延迟
// 让启动期的其他外呼先走完；部署预检的进程存活不到首轮刷新，不会触达真实接口。
// 间隔为 0（只手动刷新）时直接返回。
func (s *Service) Run(ctx context.Context, initialDelay time.Duration) {
	if s.interval <= 0 {
		return
	}
	timer := time.NewTimer(initialDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.Refresh(ctx)
			timer.Reset(s.interval)
		}
	}
}

// Entries 返回最近一次刷新的结果副本。尚未刷新过时（进程刚启动、首轮延迟还没到），
// 按当前配置的来源给出占位条目：FetchedAt 为零值、没有窗口。管理面据此显示「尚未
// 读取」，而不是在启动后的头几十秒里整块消失、让人以为没有配置套餐。
func (s *Service) Entries() []Entry {
	s.mu.RLock()
	refreshed := s.last != nil
	cached := s.entries
	s.mu.RUnlock()
	if !refreshed {
		return s.pendingEntries()
	}
	return append([]Entry(nil), cached...)
}

func (s *Service) pendingEntries() []Entry {
	sources := s.sources(context.Background())
	entries := make([]Entry, len(sources))
	for i, source := range sources {
		entries[i] = Entry{Provider: source.Name, Windows: []Window{}}
	}
	sort.SliceStable(entries, func(a, b int) bool { return entries[a].Provider < entries[b].Provider })
	return entries
}

// Status 返回刷新节奏。
func (s *Service) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Status{IntervalSeconds: int(s.interval / time.Second), LastRefreshAt: s.last, NextRefreshAt: s.next}
}
