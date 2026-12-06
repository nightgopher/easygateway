package provider

import (
	"strings"
	"testing"

	"github.com/nightgopher/easygateway/internal/modelcatalog"
)

// catalogFixture 覆盖三种绑定：按最长路径推断（套餐与按量共用主机）、只写主机名时
// 的唯一候选、以及需要显式绑定的中转地址。
const catalogFixture = `{
  "zhipuai-coding-plan": {"api": "https://open.bigmodel.cn/api/coding/paas/v4", "models": {
    "glm-5.3": {"reasoning": true, "tool_call": true, "modalities": {"input": ["text"]},
      "limit": {"context": 1000000, "output": 131072}, "cost": {"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}},
    "glm-5.3-flash": {"reasoning": true, "tool_call": true, "modalities": {"input": ["text", "image", "video", "pdf"]},
      "limit": {"context": 1000000, "output": 131072}, "cost": {"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}}
  }},
  "zhipuai": {"api": "https://open.bigmodel.cn/api/paas/v4", "models": {
    "glm-5.3": {"reasoning": true, "tool_call": true, "modalities": {"input": ["text"]},
      "limit": {"context": 128000, "output": 16000}, "cost": {"input": 1.2, "output": 4.2, "cache_read": 0.3, "cache_write": 0}}
  }},
  "siliconflow-cn": {"api": "https://api.siliconflow.cn/v1", "models": {
    "deepseek-ai/DeepSeek-V3": {"tool_call": true, "modalities": {"input": ["text"]},
      "limit": {"context": 64000, "output": 8192}, "cost": {"input": 0.5, "output": 1, "cache_read": 0, "cache_write": 0}}
  }}
}`

func useCatalogFixture(t *testing.T) {
	t.Helper()
	c, err := modelcatalog.Parse([]byte(catalogFixture))
	if err != nil {
		t.Fatal(err)
	}
	SetModelCatalog(c)
	t.Cleanup(func() { SetModelCatalog(nil) })
}

func modelNamed(t *testing.T, cfg *ProvidersConfig, provider, id string) ModelConfig {
	t.Helper()
	for _, p := range cfg.Providers {
		if p.Name != provider {
			continue
		}
		for _, m := range p.Models {
			if m.ID == id {
				return m
			}
		}
	}
	t.Fatalf("model %s/%s not configured", provider, id)
	return ModelConfig{}
}

func TestModelCatalogFillsOnlyEmptyFields(t *testing.T) {
	useCatalogFixture(t)
	cfg, err := ParseProvidersConfig([]byte(`
providers:
  - name: glm
    type: openai
    url: https://open.bigmodel.cn/api/coding/paas/v4/chat/completions
    allow_no_key: true
    models:
      # 能力写了就不动：不会因为目录说支持推理就往里加。
      - id: glm-5.3
        capabilities: [text, tool_calling, streaming]
      # 什么都没写：能力、模态、上限全部按目录补。
      - id: glm-5.3-flash
      # 目录里没有：保持原样，留空交给原有默认。
      - id: glm-unknown
  - name: sf
    type: openai
    url: https://api.siliconflow.cn
    allow_no_key: true
    models:
      - id: deepseek-ai/DeepSeek-V3
        max_output_tokens: 4096
      - id: other
`))
	if err != nil {
		t.Fatal(err)
	}

	declared := modelNamed(t, cfg, "glm", "glm-5.3")
	if strings.Join(declared.Capabilities, ",") != "text,tool_calling,streaming" {
		t.Fatalf("declared capabilities changed: %v", declared.Capabilities)
	}
	// 模态没写就按目录补（这里恰好与从能力推导的结果一致）；上限同理。
	if strings.Join(declared.InputModalities, ",") != "text" || declared.MaxInputTokens != 1000000 || declared.MaxOutputTokens != 131072 {
		t.Fatalf("modalities or token limits not filled: %+v", declared)
	}
	if declared.Pricing != nil {
		t.Fatalf("plan model must not get a price: %+v", declared.Pricing)
	}

	filled := modelNamed(t, cfg, "glm", "glm-5.3-flash")
	if strings.Join(filled.Capabilities, ",") != "text,streaming,vision,video,file,tool_calling,reasoning" {
		t.Fatalf("capabilities = %v", filled.Capabilities)
	}
	// 目录的 pdf 归入网关的 file 模态。
	if strings.Join(filled.InputModalities, ",") != "text,image,video,file" {
		t.Fatalf("modalities = %v", filled.InputModalities)
	}

	unknown := modelNamed(t, cfg, "glm", "glm-unknown")
	if len(unknown.Capabilities) != 0 || unknown.MaxInputTokens != 0 || unknown.Pricing != nil {
		t.Fatalf("model missing from the catalog was changed: %+v", unknown)
	}

	// 只写了主机名：主机下唯一候选（siliconflow-cn）被认出来；显式写的上限优先。
	deepseek := modelNamed(t, cfg, "sf", "deepseek-ai/DeepSeek-V3")
	if deepseek.MaxInputTokens != 64000 || deepseek.MaxOutputTokens != 4096 {
		t.Fatalf("limits = %d/%d", deepseek.MaxInputTokens, deepseek.MaxOutputTokens)
	}
	if deepseek.Pricing == nil || deepseek.Pricing.InputPerM != 0.5 || deepseek.Pricing.OutputPerM != 1 {
		t.Fatalf("pricing = %+v", deepseek.Pricing)
	}
	if strings.Join(deepseek.Capabilities, ",") != "text,streaming,tool_calling" {
		t.Fatalf("capabilities = %v", deepseek.Capabilities)
	}
	if other := modelNamed(t, cfg, "sf", "other"); other.Pricing != nil || len(other.Capabilities) != 0 {
		t.Fatalf("model missing from the catalog was changed: %+v", other)
	}
}

// 目录未加载时配置原样返回：补全停用不影响任何既有行为。
func TestModelCatalogDisabledLeavesConfigAlone(t *testing.T) {
	SetModelCatalog(nil)
	cfg, err := ParseProvidersConfig([]byte(`
providers:
  - name: glm
    type: openai
    url: https://open.bigmodel.cn/api/coding/paas/v4
    allow_no_key: true
    models:
      - id: glm-5.3
`))
	if err != nil {
		t.Fatal(err)
	}
	m := modelNamed(t, cfg, "glm", "glm-5.3")
	if len(m.Capabilities) != 0 || m.MaxInputTokens != 0 || m.Pricing != nil {
		t.Fatalf("config changed without a catalog: %+v", m)
	}
}

func TestModelCatalogExplicitBindingAliasAndWarning(t *testing.T) {
	useCatalogFixture(t)
	cfg, err := ParseProvidersConfig([]byte(`
providers:
  # 中转地址在目录里不存在：catalog 字段把它绑到按量条目，单价随之补全。
  - name: relay
    type: openai
    url: https://relay.example.com/v1/chat/completions
    catalog: zhipuai
    allow_no_key: true
    models:
      - id: my-glm
        aliases: [glm-5.3]
  # 写错的目录 id：不阻断，但校验要给出警告。
  - name: typo
    type: openai
    url: https://relay.example.com/v1
    catalog: no-such-provider
    allow_no_key: true
    models:
      - id: glm-typo
  # 订阅类 provider 不参与推断：目录里有 openai 也认，除非显式绑定。
  - name: chatgpt
    type: chatgpt
    url: https://chatgpt.com/backend-api
    models:
      - id: gpt-6.1-sol
`))
	if err != nil {
		t.Fatal(err)
	}

	// 别名也能查到目录条目。
	aliased := modelNamed(t, cfg, "relay", "my-glm")
	if aliased.Pricing == nil || aliased.Pricing.InputPerM != 1.2 || aliased.Pricing.CacheReadPerM != 0.3 {
		t.Fatalf("explicit binding did not fill pricing: %+v", aliased.Pricing)
	}
	if aliased.MaxInputTokens != 128000 {
		t.Fatalf("limits came from the wrong catalog entry: %+v", aliased)
	}
	if typo := modelNamed(t, cfg, "typo", "glm-typo"); typo.Pricing != nil {
		t.Fatalf("unknown catalog id must not fill anything: %+v", typo)
	}
	if untouched := modelNamed(t, cfg, "chatgpt", "gpt-6.1-sol"); untouched.MaxInputTokens != 0 || len(untouched.Capabilities) != 0 {
		t.Fatalf("subscription provider must not be inferred: %+v", untouched)
	}

	report := ValidateProvidersConfig(cfg, ValidationOptions{})
	var warned bool
	for _, d := range report.Diagnostics {
		if d.Level == "warning" && d.Path == "providers[1].catalog" && strings.Contains(d.Message, `"no-such-provider"`) {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("missing catalog warning: %+v", report.Diagnostics)
	}
	if !report.Valid() {
		t.Fatalf("an unknown catalog id must not be an error: %+v", report.Diagnostics)
	}

	status := ModelCatalogReport(cfg)
	if !status.Enabled || status.Providers != 3 || status.Models != 4 {
		t.Fatalf("status = %+v", status)
	}
	want := map[string]CatalogBinding{
		"relay":   {Provider: "relay", Catalog: "zhipuai", Match: "explicit", Models: 1, Found: 1},
		"typo":    {Provider: "typo", Match: "unresolved", Models: 1, Found: 0},
		"chatgpt": {Provider: "chatgpt", Match: "disabled", Models: 1, Found: 0},
	}
	if len(status.Bindings) != len(want) {
		t.Fatalf("bindings = %+v", status.Bindings)
	}
	for _, binding := range status.Bindings {
		if binding != want[binding.Provider] {
			t.Fatalf("binding = %+v, want %+v", binding, want[binding.Provider])
		}
	}
}
