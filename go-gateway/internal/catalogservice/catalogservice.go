// Package catalogservice 管理 models.dev 目录：启动时装载（磁盘缓存与编译期内嵌的
// 快照里取较新的那个），在后台或管理端请求时刷新，并把目录交给 provider 配置层
// 去补全 providers.yaml 里留空的模型元数据。
//
// 目录只是「锦上添花」：它的任何失败都只是少补一些字段——装载失败时停用补全，
// 刷新失败时继续用旧目录，都不能影响请求转发。
package catalogservice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/nightgopher/easygateway/internal/modelcatalog"
	"github.com/nightgopher/easygateway/internal/provider"
)

const (
	// DefaultURL 是 models.dev 开放目录的地址。
	DefaultURL = "https://models.dev/api.json"
	// DefaultRefreshInterval 是两次后台刷新之间的间隔。目录变化不频繁，每天一次足够。
	DefaultRefreshInterval = 24 * time.Hour
	// CacheFile 是目录在网关主目录里的缓存文件名。
	CacheFile = "models-dev.json"

	fetchTimeout = 30 * time.Second
)

// ErrRefreshDisabled 表示没有配置目录地址，只能用缓存或内嵌快照。
var ErrRefreshDisabled = errors.New("model catalog refresh is disabled: MODEL_CATALOG_URL is empty")

// Options 配置 Service。
type Options struct {
	// CachePath 是磁盘缓存路径；为空表示只用内嵌快照、不落盘。
	CachePath string
	// FetchURL 是目录地址；为空表示不联网。
	FetchURL string
	// Proxy 是刷新目录时的出口声明（"" / direct / 绝对 URL），语义同 provider 的 proxy。
	Proxy string
	// RefreshEvery 是两次后台刷新的间隔；0 表示不在后台刷新，只响应手动刷新。
	RefreshEvery time.Duration
	// AfterRefresh 在后台刷新成功之后调用（通常用它让配置重新加载一次）。手动
	// 刷新（Refresh）不调用它：调用方自己决定何时重新加载，免得一次刷新触发两次。
	AfterRefresh func(modelcatalog.SourceInfo)
	// Client 替换刷新用的 HTTP 客户端（测试用）；为空时按 Proxy 构造。
	Client *http.Client
	Logger *log.Logger
}

type Service struct {
	mu           sync.Mutex
	cachePath    string
	fetchURL     string
	refreshEvery time.Duration
	afterRefresh func(modelcatalog.SourceInfo)
	client       *http.Client
	logger       *log.Logger
	loaded       *modelcatalog.Catalog
}

// New 创建目录服务。Proxy 声明非法时返回错误。
func New(opts Options) (*Service, error) {
	s := &Service{
		cachePath:    opts.CachePath,
		fetchURL:     opts.FetchURL,
		refreshEvery: opts.RefreshEvery,
		afterRefresh: opts.AfterRefresh,
		client:       opts.Client,
		logger:       opts.Logger,
	}
	if s.client == nil {
		transport, err := provider.TransportWithProxy(opts.Proxy)
		if err != nil {
			return nil, fmt.Errorf("model catalog proxy: %w", err)
		}
		s.client = &http.Client{Transport: transport, Timeout: fetchTimeout}
	}
	return s, nil
}

// LoadOffline 装载目录并交给配置层，不联网：磁盘缓存与内嵌快照里取较新的那个。
// cachePath 为空时只用内嵌快照。供启动流程与离线的 config check 共用。
func LoadOffline(cachePath string) (*modelcatalog.Catalog, modelcatalog.SourceInfo, error) {
	candidates := []*modelcatalog.Catalog{}
	if cachePath != "" {
		if c, err := modelcatalog.LoadFile(cachePath); err == nil {
			candidates = append(candidates, c)
		}
	}
	// 内嵌快照解不开意味着编译进来的数据坏了；缓存若读得到仍可用，否则目录不可用。
	if embedded, err := modelcatalog.LoadBuiltin(); err == nil {
		candidates = append(candidates, embedded)
	} else if len(candidates) == 0 {
		return nil, modelcatalog.SourceInfo{}, fmt.Errorf("model catalog unavailable: %w", err)
	}
	// 后面的胜出：缓存与快照一样新时用缓存。
	best := candidates[0]
	for _, c := range candidates[1:] {
		if !c.Info().FetchedAt.Before(best.Info().FetchedAt) {
			best = c
		}
	}
	return best, best.Info(), nil
}

// Load 装载目录并交给配置层。缓存与内嵌快照都解不开时停用补全并返回错误。
func (s *Service) Load() (modelcatalog.SourceInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, info, err := LoadOffline(s.cachePath)
	if err != nil {
		provider.SetModelCatalog(nil)
		return modelcatalog.SourceInfo{}, err
	}
	s.loaded = c
	provider.SetModelCatalog(c)
	return info, nil
}

// Info 返回当前目录的来源与新鲜度；尚未装载时为零值。
func (s *Service) Info() modelcatalog.SourceInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded == nil {
		return modelcatalog.SourceInfo{}
	}
	return s.loaded.Info()
}

// Refresh 从上游拉取目录并替换当前目录，再调用 OnRefresh。新目录解不开、或缓存
// 写不进磁盘时保留旧目录：绝不换上一份明知有问题的数据。
func (s *Service) Refresh(ctx context.Context) (modelcatalog.SourceInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fetchURL == "" {
		return modelcatalog.SourceInfo{}, ErrRefreshDisabled
	}
	data, err := modelcatalog.Fetch(ctx, s.client, s.fetchURL)
	if err != nil {
		return modelcatalog.SourceInfo{}, err
	}
	parsed, err := modelcatalog.Parse(data)
	if err != nil {
		return modelcatalog.SourceInfo{}, fmt.Errorf("fetched model catalog is invalid: %w", err)
	}
	if s.cachePath == "" {
		// 不落盘时没有缓存层可读，直接采用刚验证过的目录。
		s.adopt(parsed)
		return parsed.Info(), nil
	}
	if err := modelcatalog.SaveFile(s.cachePath, data, time.Now().UTC()); err != nil {
		return modelcatalog.SourceInfo{}, err
	}
	c, info, err := LoadOffline(s.cachePath)
	if err != nil {
		return modelcatalog.SourceInfo{}, err
	}
	s.adopt(c)
	return info, nil
}

func (s *Service) adopt(c *modelcatalog.Catalog) {
	s.loaded = c
	provider.SetModelCatalog(c)
}

// Run 在目录需要刷新时刷新，此后按固定间隔刷新，直到 ctx 结束。首轮时机见
// firstDelay；失败只记日志，下一轮再试。每次后台刷新成功后调用 AfterRefresh，
// 让补全结果尽快生效。
func (s *Service) Run(ctx context.Context, initialDelay time.Duration) {
	if s.fetchURL == "" || s.refreshEvery <= 0 {
		return
	}
	timer := time.NewTimer(s.firstDelay(initialDelay, time.Now()))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			refreshCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
			info, err := s.Refresh(refreshCtx)
			cancel()
			if err != nil {
				if ctx.Err() == nil && s.logger != nil {
					s.logger.Printf("model catalog refresh failed, keeping the current catalog: %v", err)
				}
			} else if s.afterRefresh != nil {
				s.afterRefresh(info)
			}
			timer.Reset(s.refreshEvery)
		}
	}
}

// firstDelay 决定首轮刷新何时进行：目录还新鲜（上次抓取不到一个刷新周期）就等到
// 它过了周期再刷新，免得每次重启都下载一遍；否则在 initialDelay 之后尽快刷新。
// initialDelay 也保证启动期的其他工作先走完——部署预检的进程存活不到首轮刷新，
// 不会触网。
func (s *Service) firstDelay(initialDelay time.Duration, now time.Time) time.Duration {
	fetchedAt := s.Info().FetchedAt
	if fetchedAt.IsZero() {
		return initialDelay
	}
	if untilStale := fetchedAt.Add(s.refreshEvery).Sub(now); untilStale > initialDelay {
		return untilStale
	}
	return initialDelay
}
