package provider

import (
	"sync"
	"time"

	"github.com/nightgopher/easygateway/internal/modelcatalog"
)

// models.dev 目录是进程级的只读依赖：配置加载时用它补全 providers.yaml 里留空的
// 模型元数据。与 .env 覆盖层一样由 main 在启动时设置，未设置时补全停用。
var modelCatalog struct {
	sync.RWMutex
	catalog *modelcatalog.Catalog
}

// SetModelCatalog 设置 models.dev 目录；nil 表示停用补全。目录构造后只读，可以被
// 并发的配置加载共享。
func SetModelCatalog(c *modelcatalog.Catalog) {
	modelCatalog.Lock()
	modelCatalog.catalog = c
	modelCatalog.Unlock()
}

func currentModelCatalog() *modelcatalog.Catalog {
	modelCatalog.RLock()
	defer modelCatalog.RUnlock()
	return modelCatalog.catalog
}

// catalogInferrable 报告这种类型的 provider 能否按上游地址推断目录条目。账号渠道与
// 订阅类 provider 的地址不是 models.dev 收录的开放接口，只认 catalog 字段的显式绑定。
func catalogInferrable(providerType string) bool {
	return providerType == "openai" || providerType == "anthropic"
}

// resolveCatalogProvider 把一个 provider 映射到目录里的 provider id。
func resolveCatalogProvider(c *modelcatalog.Catalog, p *ProviderConfig) (string, bool) {
	if p.Catalog == "" && !catalogInferrable(p.Type) {
		return "", false
	}
	return c.ResolveProvider(p.URL, p.Catalog)
}

// catalogEntry 按 provider id 取模型的目录条目：先按模型 ID 查，查不到再按别名查。
func catalogEntry(c *modelcatalog.Catalog, providerID string, m *ModelConfig) (modelcatalog.Entry, bool) {
	if entry, ok := c.Lookup(providerID, m.ID); ok {
		return entry, true
	}
	for _, alias := range m.Aliases {
		if entry, ok := c.Lookup(providerID, alias); ok {
			return entry, true
		}
	}
	return modelcatalog.Entry{}, false
}

// applyModelCatalog 用目录补全配置里留空的模型元数据。只填空缺：YAML 里写了的能力、
// 模态、token 上限与单价永远优先，能力列表不会被增删。补全只作用于内存里的配置，
// 不写回 providers.yaml；目录里查不到的模型原样保留。
func applyModelCatalog(cfg *ProvidersConfig) {
	c := currentModelCatalog()
	if c == nil {
		return
	}
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		providerID, ok := resolveCatalogProvider(c, p)
		if !ok {
			continue
		}
		for j := range p.Models {
			enrichModelConfig(c, providerID, &p.Models[j])
		}
	}
}

func enrichModelConfig(c *modelcatalog.Catalog, providerID string, m *ModelConfig) {
	entry, ok := catalogEntry(c, providerID, m)
	if !ok {
		return
	}
	if len(m.Capabilities) == 0 {
		m.Capabilities = catalogCapabilities(entry)
	}
	if len(m.InputModalities) == 0 {
		m.InputModalities = catalogModalities(entry.InputModalities)
	}
	if m.MaxInputTokens == 0 {
		m.MaxInputTokens = entry.ContextTokens
	}
	if m.MaxOutputTokens == 0 {
		m.MaxOutputTokens = entry.OutputTokens
	}
	if m.Pricing == nil && entry.HasPrice {
		m.Pricing = &ModelPricing{
			InputPerM:      entry.InputPerM,
			OutputPerM:     entry.OutputPerM,
			CacheReadPerM:  entry.CacheReadPerM,
			CacheWritePerM: entry.CacheWritePerM,
		}
	}
}

// catalogCapabilities 把目录条目翻译成网关的能力名：对话模型一律按文本与流式处理，
// 图片、视频、音频、PDF 输入分别对应视觉、视频、音频、文件能力，工具与推理按目录
// 给出的事实来。目录没说支持的就是不支持——这正是用它取代「未声明即全都支持」
// 这条乐观默认的意义。
func catalogCapabilities(e modelcatalog.Entry) []string {
	capabilities := []string{CapabilityText, CapabilityStreaming}
	for _, modality := range e.InputModalities {
		switch modality {
		case "image":
			capabilities = append(capabilities, CapabilityVision)
		case "video":
			capabilities = append(capabilities, CapabilityVideo)
		case "audio":
			capabilities = append(capabilities, CapabilityAudio)
		case "pdf":
			capabilities = append(capabilities, CapabilityFile)
		}
	}
	if e.ToolCall {
		capabilities = append(capabilities, CapabilityToolCall)
	}
	if e.Reasoning {
		capabilities = append(capabilities, CapabilityReasoning)
	}
	return capabilities
}

// catalogModalities 把目录的输入模态翻译成网关的模态名（PDF 归入文件）。
func catalogModalities(modalities []string) []string {
	result := make([]string, 0, len(modalities))
	for _, modality := range modalities {
		if modality == "pdf" {
			modality = "file"
		}
		result = append(result, modality)
	}
	return result
}

// CatalogBinding 说明一个 provider 绑定到了目录里的哪个条目。
type CatalogBinding struct {
	Provider string `json:"provider"`
	Catalog  string `json:"catalog,omitempty"`
	// Match 是绑定方式：explicit（catalog 字段）、inferred（按上游地址推断）、
	// unresolved（目录里没有，或地址无法区分）、disabled（这种类型只认显式绑定）。
	Match  string `json:"match"`
	Models int    `json:"models"`
	// Found 是能在目录里查到的模型数，其余模型保持 providers.yaml 的原样。
	Found int `json:"found"`
}

// ModelCatalogStatus 是目录来源与各 provider 绑定情况的汇总，供 Admin API 展示。
type ModelCatalogStatus struct {
	Enabled   bool             `json:"enabled"`
	Source    string           `json:"source,omitempty"`
	FetchedAt *time.Time       `json:"fetched_at,omitempty"`
	Providers int              `json:"providers"`
	Models    int              `json:"models"`
	Bindings  []CatalogBinding `json:"bindings"`
	// ReloadError 非空表示目录已刷新、但配置重新加载失败，新的补全结果尚未生效。
	ReloadError string `json:"reload_error,omitempty"`
}

// ModelCatalogReport 汇总目录信息，以及 cfg 里每个 provider 的绑定情况。
func ModelCatalogReport(cfg *ProvidersConfig) ModelCatalogStatus {
	status := ModelCatalogStatus{Bindings: []CatalogBinding{}}
	c := currentModelCatalog()
	if c == nil {
		return status
	}
	info := c.Info()
	status.Enabled, status.Source, status.Providers, status.Models = true, info.Source, info.Providers, info.Models
	if !info.FetchedAt.IsZero() {
		fetchedAt := info.FetchedAt
		status.FetchedAt = &fetchedAt
	}
	for _, p := range cfg.Providers {
		binding := CatalogBinding{Provider: p.Name, Match: "unresolved", Models: len(p.Models)}
		if p.Catalog == "" && !catalogInferrable(p.Type) {
			binding.Match = "disabled"
		} else if providerID, ok := resolveCatalogProvider(c, &p); ok {
			binding.Catalog, binding.Match = providerID, "inferred"
			if p.Catalog != "" {
				binding.Match = "explicit"
			}
			for i := range p.Models {
				if _, ok := catalogEntry(c, providerID, &p.Models[i]); ok {
					binding.Found++
				}
			}
		}
		status.Bindings = append(status.Bindings, binding)
	}
	return status
}
