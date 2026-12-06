package main

import (
	"context"
	"fmt"
	"log"
	"path"
	"sync"
	"time"

	"github.com/nightgopher/easygateway/internal/provider"
	"github.com/nightgopher/easygateway/internal/safego"
)

// defaultDiscoveryInterval 默认同步间隔。上游清单变化不频繁，30 分钟足够及时；
// interval_seconds 可按 provider 覆盖。
const defaultDiscoveryInterval = 30 * time.Minute

// discoverySyncTimeout 单轮同步的上游请求预算，与 easycode 目录同步一致。
const discoverySyncTimeout = 25 * time.Second

// modelDiscoveryRunner 维护一个开启 model_discovery 的 openai provider：定期
// 拉上游 /v1/models，在内存里动态注册/下线模型（不回写 providers.yaml）。
// 与 easycode 目录同步同构：双 router 都要应用——native 上的条目会在每次 YAML
// 重载时经 IncludeMissingConfiguration 自动补挂回活动 router。
// 拉取失败（上游不可达、key 缺失）跳过本轮，现有清单保持不变。
type modelDiscoveryRunner struct {
	name     string
	path     string
	router   *provider.Router
	native   *provider.Router
	reloader *provider.ConfigReloader
	logger   *log.Logger

	mu      sync.Mutex
	lastIDs map[string]bool
}

// sync 拉一次上游清单并原子应用到双 router，返回本轮对外注册的模型 ID。
func (r *modelDiscoveryRunner) sync(ctx context.Context) ([]string, error) {
	pc, ok := discoveryProviderConfig(r.path, r.name)
	if !ok {
		// 配置里已删除或关闭 discovery：清空该渠道的动态模型，保持自愈能力。
		r.applyEntries(nil)
		r.swapLastIDs(nil)
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, discoverySyncTimeout)
	defer cancel()
	ids, err := provider.FetchProviderModels(ctx, pc)
	if err != nil {
		return nil, err
	}
	ids = filterDiscoveredModels(ids, pc.ModelDiscovery)
	r.applyEntries(buildDiscoveredEntries(pc, ids))
	return ids, nil
}

// applyEntries 在 reloader 锁内替换双 router 的该渠道动态模型，与 YAML 重载互斥。
func (r *modelDiscoveryRunner) applyEntries(entries []provider.DynamicChannelModel) {
	r.reloader.Synchronize(func() {
		r.native.ReplaceDynamicChannelModels(r.name, entries)
		r.router.ReplaceDynamicChannelModels(r.name, entries)
	})
}

// currentInterval 读取当前配置的同步间隔（配置热调随即生效）。
func (r *modelDiscoveryRunner) currentInterval() time.Duration {
	if pc, ok := discoveryProviderConfig(r.path, r.name); ok && pc.ModelDiscovery.IntervalSeconds > 0 {
		return time.Duration(pc.ModelDiscovery.IntervalSeconds) * time.Second
	}
	return defaultDiscoveryInterval
}

// run 长驻循环：启动立即同步一次，之后按 interval 周期同步。
func (r *modelDiscoveryRunner) run(ctx context.Context) {
	interval := r.refresh(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// refresh 返回当前配置的间隔，允许随配置热调重建 ticker。
			if next := r.refresh(ctx); next != interval {
				interval = next
				ticker.Reset(next)
			}
		}
	}
}

// refresh 执行一轮同步并记录增删日志；返回本轮实际生效的同步间隔。
func (r *modelDiscoveryRunner) refresh(ctx context.Context) time.Duration {
	safego.Run(r.logger, "model discovery sync "+r.name, func() {
		ids, err := r.sync(ctx)
		if err != nil {
			r.logger.Printf("Model discovery (%s) refresh failed, keeping previous catalog: %v", r.name, err)
			return
		}
		prev := r.swapLastIDs(ids)
		added, removed := diffIDSets(prev, ids)
		if added > 0 || removed > 0 {
			r.logger.Printf("Model discovery (%s): +%d/-%d models, now %d", r.name, added, removed, len(ids))
		}
	})
	return r.currentInterval()
}

// swapLastIDs 记录本轮清单并返回上一轮的。
func (r *modelDiscoveryRunner) swapLastIDs(ids []string) map[string]bool {
	cur := make(map[string]bool, len(ids))
	for _, id := range ids {
		cur[id] = true
	}
	r.mu.Lock()
	prev := r.lastIDs
	r.lastIDs = cur
	r.mu.Unlock()
	return prev
}

// diffIDSets 对比两轮清单，返回新增与移除的数量。
func diffIDSets(prev map[string]bool, ids []string) (added, removed int) {
	for _, id := range ids {
		if !prev[id] {
			added++
		}
	}
	removed = len(prev) - (len(ids) - added)
	if removed < 0 {
		removed = 0
	}
	return added, removed
}

// discoveryProviderConfig 从 providers.yaml 找到指定 provider 的当前配置，
// 仅当它仍存在且 discovery 开启时返回 true（每次同步重读文件，配置改动热生效）。
func discoveryProviderConfig(configPath, name string) (*provider.ProviderConfig, bool) {
	cfg, err := provider.LoadProvidersConfig(configPath)
	if err != nil {
		return nil, false
	}
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		if p.Name == name && p.ModelDiscovery != nil && p.ModelDiscovery.Enabled {
			return p, true
		}
	}
	return nil, false
}

// filterDiscoveredModels 应用 include/exclude glob（path.Match 语法）。
// include 为空 = 全部；exclude 优先于 include。
func filterDiscoveredModels(ids []string, dc *provider.ModelDiscoveryConfig) []string {
	if dc == nil || (len(dc.Include) == 0 && len(dc.Exclude) == 0) {
		return ids
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if len(dc.Include) > 0 && !matchAnyPattern(dc.Include, id) {
			continue
		}
		if matchAnyPattern(dc.Exclude, id) {
			continue
		}
		out = append(out, id)
	}
	return out
}

func matchAnyPattern(patterns []string, id string) bool {
	for _, pattern := range patterns {
		if ok, _ := path.Match(pattern, id); ok {
			return true
		}
	}
	return false
}

// buildDiscoveredEntries 为过滤后的模型 ID 构造「一个模型一个实例」的动态条目。
// 共享同一个基础 provider（与静态注册一致），实例名直接用上游模型 ID。
func buildDiscoveredEntries(pc *provider.ProviderConfig, ids []string) []provider.DynamicChannelModel {
	if len(ids) == 0 {
		return nil
	}
	base, err := provider.NewOpenAIProviderFromConfig(pc)
	if err != nil {
		// FetchProviderModels 已做过同样的构造校验，正常到不了这里。
		return nil
	}
	entries := make([]provider.DynamicChannelModel, 0, len(ids))
	for _, id := range ids {
		caps, modalities := provider.DiscoveredModelMetadata(pc.ModelDiscovery, id)
		entries = append(entries, provider.DynamicChannelModel{
			Provider: provider.NewBoundModelProviderWrapper(base, id, caps),
			Info: provider.ModelInfo{
				ID:              id,
				Provider:        pc.Name,
				Protocol:        "openai",
				Capabilities:    caps,
				InputModalities: modalities,
				Description:     "上游自动发现（" + pc.Name + " 渠道）",
			},
		})
	}
	return entries
}

// modelDiscoveryRegistry 收集全部发现器，供 /admin 手动刷新端点定位。
type modelDiscoveryRegistry struct {
	mu      sync.Mutex
	runners map[string]*modelDiscoveryRunner
}

// Refresh 立即同步指定 provider 的上游清单。
func (g *modelDiscoveryRegistry) Refresh(ctx context.Context, name string) ([]string, error) {
	g.mu.Lock()
	runner, ok := g.runners[name]
	g.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("provider %s 没有开启模型发现", name)
	}
	return runner.sync(ctx)
}

// registryScanInterval 注册表定期扫描 providers.yaml 的间隔：配置里新开启
// model_discovery 的渠道在最多一个周期内自动补启 runner，无需重启网关。
// 测试在调用 startModelDiscovery 之前改短它；启动时取值，之后不再读取。
var registryScanInterval = time.Minute

// startModelDiscovery 为 providers.yaml 里开启 model_discovery 的 openai
// provider 各启动一个后台同步循环，返回注册表供管理端点使用。configPath
// 加载失败只降级为不启动（YAML 重载器会另行报告配置错误）。
func startModelDiscovery(ctx context.Context, router, native *provider.Router, reloader *provider.ConfigReloader, configPath string, logger *log.Logger) *modelDiscoveryRegistry {
	registry := &modelDiscoveryRegistry{runners: map[string]*modelDiscoveryRunner{}}
	cfg, err := provider.LoadProvidersConfig(configPath)
	if err != nil {
		logger.Printf("Model discovery disabled: load providers.yaml: %v", err)
		return registry
	}
	for i := range cfg.Providers {
		registry.spawnRunner(ctx, &cfg.Providers[i], router, native, reloader, configPath, logger)
	}
	// 运行中新开启 discovery 的渠道由扫描器补启；已关闭的渠道保留 runner
	// （其下一轮 sync 清空动态模型，配置恢复后自愈），不重复补启。
	// 扫描间隔在启动协程之前读取：被取消的协程仍可能晚一步才跑起来，那时
	// 再去读 registryScanInterval 会与测试改写它撞上。
	scanInterval := registryScanInterval
	safego.Go(logger, "model discovery registry", func() {
		registry.watchSpawn(ctx, scanInterval, router, native, reloader, configPath, logger)
	})
	return registry
}

// spawnRunner 为一个开启 discovery 的 provider 创建并启动 runner；已在运行
// 则跳过。返回是否新启动了。
func (g *modelDiscoveryRegistry) spawnRunner(ctx context.Context, pc *provider.ProviderConfig, router, native *provider.Router, reloader *provider.ConfigReloader, configPath string, logger *log.Logger) bool {
	if pc.ModelDiscovery == nil || !pc.ModelDiscovery.Enabled {
		return false
	}
	if pc.Type != "openai" {
		logger.Printf("Model discovery (%s): skipped, only openai providers support it", pc.Name)
		return false
	}
	g.mu.Lock()
	if _, exists := g.runners[pc.Name]; exists {
		g.mu.Unlock()
		return false
	}
	runner := &modelDiscoveryRunner{name: pc.Name, path: configPath, router: router, native: native, reloader: reloader, logger: logger, lastIDs: map[string]bool{}}
	g.runners[pc.Name] = runner
	g.mu.Unlock()
	safego.Go(logger, "model discovery "+pc.Name, func() { runner.run(ctx) })
	logger.Printf("Model discovery (%s) enabled: interval %s, include %v, exclude %v", pc.Name, runner.currentInterval(), pc.ModelDiscovery.Include, pc.ModelDiscovery.Exclude)
	return true
}

// watchSpawn 定期扫描 providers.yaml，给新开启 discovery 的 provider 补启
// runner。加载失败静默跳过（YAML 重载器会另行报告配置错误）。
func (g *modelDiscoveryRegistry) watchSpawn(ctx context.Context, scanInterval time.Duration, router, native *provider.Router, reloader *provider.ConfigReloader, configPath string, logger *log.Logger) {
	ticker := time.NewTicker(scanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cfg, err := provider.LoadProvidersConfig(configPath)
			if err != nil {
				continue
			}
			for i := range cfg.Providers {
				if pc := &cfg.Providers[i]; pc.ModelDiscovery != nil && pc.ModelDiscovery.Enabled {
					g.spawnRunner(ctx, pc, router, native, reloader, configPath, logger)
				}
			}
		}
	}
}
