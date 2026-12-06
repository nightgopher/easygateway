package main

import (
	"context"
	"sort"
	"time"

	"github.com/nightgopher/easygateway/internal/provider"
	"github.com/nightgopher/easygateway/internal/quotaservice"
)

// planQuotaInitialDelay 是启动后到首轮额度刷新的等待时间。
const planQuotaInitialDelay = 20 * time.Second

// planQuotaSources 从生效配置里挑出可查询额度窗口的 provider。每次刷新时重新取，
// 配置热加载（新增 provider、轮换 key）之后下一轮即可见。
func planQuotaSources(reloader *provider.ConfigReloader) func(context.Context) []quotaservice.Source {
	return func(context.Context) []quotaservice.Source {
		cfg := reloader.AppliedConfig()
		if cfg == nil {
			return nil
		}
		sources := []quotaservice.Source{}
		for _, p := range cfg.Providers {
			// 只认 openai / anthropic 这两类按 URL 接入的标准上游；订阅与账号渠道的
			// 额度语义各不相同，不走这里。
			if p.Type != "openai" && p.Type != "anthropic" {
				continue
			}
			if !quotaservice.IsZhipuPlanURL(p.URL) {
				continue
			}
			sources = append(sources, quotaservice.Source{
				Name:    p.Name,
				BaseURL: p.URL,
				APIKey:  reloader.APIKeyForProvider(p),
				Proxy:   p.Proxy,
			})
		}
		sort.Slice(sources, func(i, j int) bool { return sources[i].Name < sources[j].Name })
		return sources
	}
}
