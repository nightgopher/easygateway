package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
)

// upstreamModelsEndpoint 从 openai 类型 provider 的 chat/completions URL 推导
// 模型清单端点。providers.yaml 里的 url 有两种写法，都要兼容：
//
//	.../v1/chat/completions → .../v1/models   （完整端点写法）
//	https://host            → https://host/v1/models（裸域名写法）
func upstreamModelsEndpoint(chatURL string) string {
	trimmed := strings.TrimRight(chatURL, "/")
	if strings.HasSuffix(trimmed, "/chat/completions") {
		return strings.TrimSuffix(trimmed, "/chat/completions") + "/models"
	}
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed + "/models"
	}
	return trimmed + "/v1/models"
}

// fetchUpstreamModels GET 上游模型清单。鉴权与 chat 请求一致（applyAuth 兼容
// 静态 api_key 与渠道动态令牌）；非 200 视为本轮失败，由调用方保持现有清单。
func (p *OpenAIProvider) fetchUpstreamModels(ctx context.Context) ([]string, error) {
	endpoint := upstreamModelsEndpoint(p.config.URL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "go-llm-gateway/1.0")
	p.config.applyAuth(req, true)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("models endpoint %s returned %d", endpoint, resp.StatusCode)
	}
	return parseOpenAIModelsResponse(body)
}

// FetchProviderModels 从 providers.yaml 的 provider 配置出发拉取上游模型 ID
// 清单。key 缺失时返回错误，调用方跳过本轮（动态清单保持不变）。
func FetchProviderModels(ctx context.Context, cfg *ProviderConfig) ([]string, error) {
	base, err := NewOpenAIProviderFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	openai, ok := base.(*OpenAIProvider)
	if !ok {
		return nil, fmt.Errorf("provider %s is not an openai-compatible provider", cfg.Name)
	}
	return openai.fetchUpstreamModels(ctx)
}

// parseOpenAIModelsResponse 解析 OpenAI {data:[{id}]} 形状；兼容顶层数组与
// 字符串/对象混合条目（复用 codex 模型清单的宽容解析）。
func parseOpenAIModelsResponse(body []byte) ([]string, error) {
	var root any
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, fmt.Errorf("decode models response: %w", err)
	}
	ids := make([]string, 0)
	seen := make(map[string]bool)
	for _, entry := range codexModelsArray(root) {
		var id string
		switch e := entry.(type) {
		case string:
			id = e
		case map[string]any:
			id = codexString(e, "id", "model", "name")
		}
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("models response contained no models")
	}
	return ids, nil
}

// DiscoveredModelMetadata 计算一个被发现模型的对外能力声明：基线
// text/tool_calling/streaming/reasoning，capability_rules 按名字模式命中的
// 依次叠加；显式声明的模态整体优先。
func DiscoveredModelMetadata(dc *ModelDiscoveryConfig, modelID string) ([]string, []string) {
	// 基线显式作种子：normalizeModelCapabilities 只对空声明补全基线，
	// 规则叠加后（如 gemini-* → vision）不能再走那个分支。
	caps := []string{CapabilityText, CapabilityToolCall, CapabilityStreaming, CapabilityReasoning}
	var explicit []string
	if dc != nil {
		for _, rule := range dc.CapabilityRules {
			if ok, _ := path.Match(rule.Match, modelID); !ok {
				continue
			}
			caps = append(caps, rule.Capabilities...)
			explicit = append(explicit, rule.InputModalities...)
		}
	}
	normalized := normalizeModelCapabilities(caps)
	return normalized, modelInputModalities(normalized, explicit)
}
