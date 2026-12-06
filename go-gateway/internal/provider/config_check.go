package provider

import (
	"fmt"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/nightgopher/easygateway/internal/corspolicy"
)

// ValidationOptions separates offline syntax checks from credential readiness.
// ExternalProviders are instances installed by the application outside YAML.
type ValidationOptions struct {
	CheckEnvironment  bool
	AllowMissingKeys  bool
	ExternalProviders []string
}

type ConfigDiagnostic struct {
	Level   string `json:"level"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

type ConfigReport struct {
	Providers   int                `json:"providers"`
	Models      int                `json:"models"`
	Chains      int                `json:"chains"`
	Diagnostics []ConfigDiagnostic `json:"diagnostics"`
}

func (r ConfigReport) Valid() bool {
	for _, d := range r.Diagnostics {
		if d.Level == "error" {
			return false
		}
	}
	return true
}

func (r ConfigReport) Err() error {
	var messages []string
	for _, d := range r.Diagnostics {
		if d.Level == "error" {
			messages = append(messages, d.Path+": "+d.Message)
		}
	}
	if len(messages) == 0 {
		return nil
	}
	return fmt.Errorf("invalid providers configuration: %s", strings.Join(messages, "; "))
}

// ValidateProvidersConfig never opens a network connection or reads OAuth files.
// It reports environment variable names, never their values.
func ValidateProvidersConfig(cfg *ProvidersConfig, opts ValidationOptions) ConfigReport {
	r := ConfigReport{Diagnostics: []ConfigDiagnostic{}}
	add := func(level, path, message string) {
		r.Diagnostics = append(r.Diagnostics, ConfigDiagnostic{level, path, message})
	}
	if cfg == nil {
		add("error", "providers", "configuration is empty")
		return r
	}
	r.Providers, r.Chains = len(cfg.Providers), len(cfg.Chains)
	if _, err := corspolicy.NormalizeOrigins(cfg.CORS.AllowedOrigins); err != nil {
		add("error", "cors.allowed_origins", err.Error())
	}
	names, public, instances := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, name := range opts.ExternalProviders {
		instances[name] = true
	}
	usedInstances := map[string]bool{}
	channels := map[string]bool{"easycode": true}
	capabilities := map[string]bool{"text": true, "vision": true, "video": true, "file": true, "audio": true, "tool_calling": true, "streaming": true, "reasoning": true, "embedding": true, "audio_transcription": true, "systemone": true}
	modalities := map[string]bool{"text": true, "image": true, "video": true, "file": true, "audio": true}
	for i, p := range cfg.Providers {
		path := fmt.Sprintf("providers[%d]", i)
		if strings.TrimSpace(p.Name) == "" || names[p.Name] {
			add("error", path+".name", "provider name must be nonempty and unique")
		}
		names[p.Name] = true
		switch p.Type {
		case "openai", "anthropic", "chatgpt", "systemone":
			if !validProviderURL(p.URL) {
				add("error", path+".url", "must be an absolute HTTP(S) URL without credentials, query or fragment")
			}
		case "channel":
			channelName := p.Channel
			if channelName == "" {
				channelName = p.Name
			}
			if !channels[channelName] {
				add("error", path+".channel", "unknown account channel")
			}
			if p.URL != "" && !validProviderURL(p.URL) {
				add("error", path+".url", "must be an absolute HTTP(S) URL without credentials, query or fragment")
			}
		default:
			add("error", path+".type", "unknown provider type")
		}
		if p.RateLimitScope != "" && p.RateLimitScope != "model" && p.RateLimitScope != "channel" {
			add("error", path+".rate_limit_scope", "must be model or channel")
		}
		if p.RequestTimeoutSeconds < 0 || p.FirstOutputTimeoutSeconds < 0 || p.ReasoningFirstOutputTimeoutSeconds < 0 {
			add("error", path, "timeouts cannot be negative")
		}
		if p.AllowNoKey && p.Type != "openai" && p.Type != "systemone" {
			add("error", path+".allow_no_key", "only supported by openai and systemone providers")
		}
		// 显式绑定到目录里没有的 provider 多半是写错了 id：不阻断加载，但要点出来，
		// 否则这个 provider 会一直得不到补全而没有任何提示。目录未加载时不评。
		if catalog := currentModelCatalog(); p.Catalog != "" && catalog != nil {
			if _, ok := catalog.ResolveProvider(p.URL, p.Catalog); !ok {
				add("warning", path+".catalog", "models.dev has no provider "+strconv.Quote(p.Catalog)+"; model metadata is not filled in")
			}
		}
		if p.ModelDiscovery != nil {
			validateModelDiscovery(path+".model_discovery", p, add, capabilities, modalities)
		}
		if (p.Type == "openai" || p.Type == "anthropic" || p.Type == "systemone") && opts.CheckEnvironment && providerAPIKeyFromEnv(p.APIKeyEnv) == "" {
			level := "error"
			if p.AllowNoKey || opts.AllowMissingKeys {
				level = "warning"
			}
			message := "api_key_env is empty"
			if p.APIKeyEnv != "" {
				message = "environment variable " + p.APIKeyEnv + " is not set"
			}
			add(level, path+".api_key_env", message)
		}
		if len(p.Models) == 0 {
			add("error", path+".models", "must declare at least one model")
		}
		if p.Type == "chatgpt" {
			usedInstances[p.Name] = true
			instances[p.Name] = true
		}
		for j, m := range p.Models {
			r.Models++
			mp := fmt.Sprintf("%s.models[%d]", path, j)
			for _, id := range append([]string{m.ID}, m.Aliases...) {
				if strings.TrimSpace(id) == "" || public[id] {
					add("error", mp+".id", "model IDs and aliases must be nonempty and globally unique: "+id)
				}
				public[id] = true
			}
			if m.MaxInputTokens < 0 || m.MaxOutputTokens < 0 {
				add("error", mp, "token limits cannot be negative")
			}
			for _, c := range m.Capabilities {
				if !capabilities[c] {
					add("error", mp+".capabilities", "unknown capability: "+c)
				}
			}
			for _, v := range m.InputModalities {
				if !modalities[v] {
					add("error", mp+".input_modalities", "unknown modality: "+v)
				}
			}
			if m.Protocol != "" && m.Protocol != "openai" && m.Protocol != "anthropic" && m.Protocol != "responses" && m.Protocol != "systemone" {
				add("error", mp+".protocol", "unknown protocol")
			}
			if p.Type == "systemone" && ((m.Protocol != "" && m.Protocol != "systemone") || len(m.Capabilities) != 1 || m.Capabilities[0] != CapabilitySystemOne) {
				add("error", mp, "systemone providers require capabilities: [systemone] and protocol: systemone (or omitted)")
			}
			if p.Type == "chatgpt" {
				continue
			}
			instance := m.ProviderName
			if instance == "" {
				instance = providerInstanceName(p.Name, m.ID, usedInstances)
			}
			if usedInstances[instance] {
				add("error", mp+".provider_name", "duplicate provider instance: "+instance)
			}
			usedInstances[instance], instances[instance] = true, true
		}
	}
	chainNames := make([]string, 0, len(cfg.Chains))
	for name := range cfg.Chains {
		chainNames = append(chainNames, name)
	}
	sort.Strings(chainNames)
	for _, name := range chainNames {
		path := "chains." + name
		if strings.TrimSpace(name) == "" || public[name] {
			add("error", path, "chain name must be nonempty and must not shadow a model or alias")
		}
		if strings.HasPrefix(name, "easycode/") {
			add("error", path, "easycode/ is reserved for account-discovered model names")
		}
		validateChainMembers(add, instances, path, cfg.Chains[name])
	}
	// 方案里的链与 chains 用同一套规则校验：方案会被原样写回 chains，写不回去的
	// 成员在保存时就该被拒绝，而不是等到切换方案时才失败。
	profileNames := make([]string, 0, len(cfg.Profiles))
	for name := range cfg.Profiles {
		profileNames = append(profileNames, name)
	}
	sort.Strings(profileNames)
	for _, name := range profileNames {
		if strings.TrimSpace(name) == "" {
			add("error", "profiles", "profile name must be nonempty")
		}
		if len(cfg.Profiles[name]) == 0 {
			add("error", "profiles."+name, "profile must define at least one chain")
		}
		chainNames := make([]string, 0, len(cfg.Profiles[name]))
		for chain := range cfg.Profiles[name] {
			chainNames = append(chainNames, chain)
		}
		sort.Strings(chainNames)
		for _, chain := range chainNames {
			path := "profiles." + name + "." + chain
			if strings.TrimSpace(chain) == "" || public[chain] || strings.HasPrefix(chain, "easycode/") {
				add("error", path, "chain name must be nonempty, must not shadow a model or alias, and easycode/ is reserved")
			}
			validateChainMembers(add, instances, path, cfg.Profiles[name][chain])
		}
	}
	return r
}

// validateChainMembers 检查一条链（或方案里的链）的成员：非空、都是已注册的 provider
// 实例、不重复。easycode/ 前缀的成员要登录后才知道是否可用，只给警告。
func validateChainMembers(add func(level, path, message string), instances map[string]bool, path string, members []string) {
	if len(members) == 0 {
		add("error", path, "chain must not be empty")
	}
	seen := map[string]bool{}
	for _, member := range members {
		if !instances[member] {
			if strings.HasPrefix(member, "easycode/") && len(member) > len("easycode/") && !strings.ContainsAny(member, "\r\n\t\x00") {
				add("warning", path, "EasyCode model availability is checked at runtime: "+member)
			} else {
				add("error", path, "unknown provider instance: "+member)
			}
		}
		if seen[member] {
			add("error", path, "duplicate provider instance: "+member)
		}
		seen[member] = true
	}
}

func validProviderURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// validateModelDiscovery 校验 model_discovery 块：glob 必须能编译，能力/模态
// 必须在白名单内，只有 openai 类型可开启。关闭的块同样校验——写坏的模式
// 不该等开启那天才暴露。
func validateModelDiscovery(base string, p ProviderConfig, add func(level, path, message string), capabilities, modalities map[string]bool) {
	d := p.ModelDiscovery
	if d.Enabled && p.Type != "openai" {
		add("error", base, "only openai providers support model discovery")
	}
	if d.IntervalSeconds < 0 {
		add("error", base+".interval_seconds", "must not be negative")
	}
	validateGlobs := func(field string, patterns []string) {
		for i, pattern := range patterns {
			if pattern == "" {
				add("error", fmt.Sprintf("%s.%s[%d]", base, field, i), "must not be empty")
				continue
			}
			if _, err := path.Match(pattern, "probe-model"); err != nil {
				add("error", fmt.Sprintf("%s.%s[%d]", base, field, i), "invalid glob pattern: "+pattern)
			}
		}
	}
	validateGlobs("include", d.Include)
	validateGlobs("exclude", d.Exclude)
	for i, rule := range d.CapabilityRules {
		rp := fmt.Sprintf("%s.capability_rules[%d]", base, i)
		if _, err := path.Match(rule.Match, "probe-model"); err != nil {
			add("error", rp+".match", "invalid glob pattern: "+rule.Match)
		}
		for _, c := range rule.Capabilities {
			if !capabilities[c] {
				add("error", rp+".capabilities", "unknown capability: "+c)
			}
		}
		for _, m := range rule.InputModalities {
			if !modalities[m] {
				add("error", rp+".input_modalities", "unknown modality: "+m)
			}
		}
	}
}
