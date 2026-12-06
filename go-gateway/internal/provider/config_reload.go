package provider

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/joho/godotenv"
	"github.com/nightgopher/easygateway/internal/corspolicy"
)

type ConfigReloadStatus struct {
	Path          string       `json:"path"`
	Generation    uint64       `json:"generation"`
	LastAppliedAt time.Time    `json:"last_applied_at,omitempty"`
	LastError     string       `json:"last_error,omitempty"`
	Report        ConfigReport `json:"report"`
}

// ConfigReloader serializes reloads. A candidate is fully built away from the
// live router; only a successful build can replace the live routing tables.
type ConfigReloader struct {
	mu         sync.Mutex
	router     *Router
	path       string
	external   []string
	extend     func(*Router) error
	status     ConfigReloadStatus
	configured map[string]bool
	corsPolicy *corspolicy.Policy
	// envFile 是与 providers.yaml 同目录的 .env。每次重载前重读它，密钥的新增与
	// 轮换才能随热加载生效；为空表示不读 .env（只认进程环境）。
	envFile string
	// applied 是最近一次成功应用的配置，供管理面判断当前激活的方案。
	applied *ProvidersConfig
}

func NewConfigReloader(router *Router, path string, external []string, extend func(*Router) error) *ConfigReloader {
	return &ConfigReloader{router: router, path: path, external: append([]string(nil), external...), extend: extend, status: ConfigReloadStatus{Path: path}}
}

func (r *ConfigReloader) Status() ConfigReloadStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.status
	s.Report.Diagnostics = append([]ConfigDiagnostic(nil), s.Report.Diagnostics...)
	return s
}

// Synchronize serializes dynamic catalog updates with configuration reloads.
func (r *ConfigReloader) Synchronize(fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn()
}

func (r *ConfigReloader) Check() (ConfigReport, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshEnvOverlay()
	cfg, err := LoadProvidersConfig(r.path)
	if err != nil {
		return ConfigReport{}, err
	}
	report := ValidateProvidersConfig(cfg, ValidationOptions{CheckEnvironment: true, ExternalProviders: r.external})
	return report, report.Err()
}

func (r *ConfigReloader) SetCORSPolicy(policy *corspolicy.Policy) {
	r.mu.Lock()
	r.corsPolicy = policy
	r.mu.Unlock()
}

// SetEnvFile 声明随 providers.yaml 一起热加载的 .env 路径。
func (r *ConfigReloader) SetEnvFile(path string) {
	r.mu.Lock()
	r.envFile = path
	r.mu.Unlock()
}

// APIKeyForProvider 返回 provider 当前的 API key：与构造 provider 实例时取自同一个
// 地方（进程环境优先，其次热加载后的 .env）。
func (r *ConfigReloader) APIKeyForProvider(p ProviderConfig) string {
	return providerAPIKeyFromEnv(p.APIKeyEnv)
}

// refreshEnvOverlay 在每次重载前重读 .env。文件不存在是确定的「没有 .env」，清空
// 覆盖层；其他读取失败（权限、IO）含义未知，保留上一次的内容而不是当成空——否则
// 一次瞬时读失败会让所有靠 .env 取 key 的 provider 同时失去凭据。
func (r *ConfigReloader) refreshEnvOverlay() {
	if r.envFile == "" {
		return
	}
	values, err := godotenv.Read(r.envFile)
	switch {
	case err == nil:
		SetEnvOverlay(values)
	case errors.Is(err, os.ErrNotExist):
		SetEnvOverlay(nil)
	}
}

func (r *ConfigReloader) Reload() (ConfigReloadStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshEnvOverlay()
	cfg, err := LoadProvidersConfig(r.path)
	if err != nil {
		return r.reloadFailure(err)
	}
	candidate, err := r.prepare(cfg)
	if err != nil {
		return r.reloadFailure(err)
	}
	r.apply(candidate)
	return r.status, nil
}

type preparedConfig struct {
	router     *Router
	config     *ProvidersConfig
	report     ConfigReport
	configured map[string]bool
}

func (r *ConfigReloader) reloadFailure(err error) (ConfigReloadStatus, error) {
	r.status.LastError = err.Error()
	return r.status, err
}

func (r *ConfigReloader) prepare(cfg *ProvidersConfig) (*preparedConfig, error) {
	report := ValidateProvidersConfig(cfg, ValidationOptions{CheckEnvironment: true, AllowMissingKeys: true, ExternalProviders: r.external})
	if err := report.Err(); err != nil {
		return nil, err
	}
	r.router.mu.RLock()
	candidate := NewRouterWithCircuitConfig(r.router.logger, r.router.circuitConfig)
	candidate.policy = r.router.policy
	candidate.healthTTL = r.router.healthTTL
	r.router.mu.RUnlock()
	registered := RegisterProvidersFromConfig(candidate, cfg, r.router.logger)
	// Optional, unconfigured providers can stay disabled across reloads, as at
	// startup. A new or previously active provider must not silently disappear
	// because its credentials/client failed to initialize.
	activeProviders := map[string]bool{}
	for _, m := range r.router.ListModelInfos() {
		activeProviders[m.Provider] = true
	}
	configured := map[string]bool{}
	for _, p := range cfg.Providers {
		configured[p.Name] = true
		for _, m := range p.Models {
			if _, ok := registered[m.ID]; ok {
				continue
			}
			if r.status.Generation > 0 && (!r.configured[p.Name] || activeProviders[p.Name]) {
				return nil, fmt.Errorf("provider %s could not initialize model %s; previous configuration retained", p.Name, m.ID)
			}
		}
	}
	if r.extend != nil {
		if err := r.extend(candidate); err != nil {
			return nil, err
		}
	}

	return &preparedConfig{candidate, cfg, report, configured}, nil
}

func (r *ConfigReloader) apply(candidate *preparedConfig) {
	r.router.replaceConfiguration(candidate.router)
	if r.corsPolicy != nil {
		_ = r.corsPolicy.Apply(candidate.config.CORS) // Already validated by prepare.
	}
	r.configured = candidate.configured
	r.applied = candidate.config
	r.status.Generation++
	r.status.LastAppliedAt = time.Now().UTC()
	r.status.LastError = ""
	r.status.Report = candidate.report
}

// Requests already holding a provider keep that instance and its transport.
// No client, account pool or request context is closed during this swap.
func (r *Router) replaceConfiguration(candidate *Router) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, runtime := range candidate.runtime {
		if old := r.runtime[name]; old != nil {
			runtime.enabled = old.enabled
		}
	}
	for name, override := range r.modelOverrides {
		if info, ok := candidate.models[name]; ok {
			info.Capabilities = append([]string(nil), override.capabilities...)
			info.InputModalities = append([]string(nil), override.inputModalities...)
			candidate.models[name] = info
			candidate.modelOverrides[name] = override
		}
	}
	r.providers, r.chains, r.models = candidate.providers, candidate.chains, candidate.models
	r.runtime, r.modelOverrides, r.rateGroups = candidate.runtime, candidate.modelOverrides, candidate.rateGroups
}

// IncludeMissingConfiguration keeps environment-backed integrations available
// without re-running login/token refresh while a YAML reload is being built.
func (r *Router) IncludeMissingConfiguration(base *Router) {
	base.mu.RLock()
	defer base.mu.RUnlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, p := range base.providers {
		if _, exists := r.providers[name]; exists {
			continue
		}
		r.providers[name] = p
		channel := ""
		if runtime := base.runtime[name]; runtime != nil {
			channel = runtime.channel
		}
		r.runtime[name] = &providerRuntime{channel: channel, enabled: true, breaker: NewCircuitBreaker(r.circuitConfig)}
	}
	for name, chain := range base.chains {
		if _, exists := r.chains[name]; exists {
			continue
		}
		r.chains[name] = append([]string(nil), chain...)
	}
	for name, info := range base.models {
		if _, exists := r.models[name]; exists {
			continue
		}
		info.Capabilities = append([]string(nil), info.Capabilities...)
		info.InputModalities = append([]string(nil), info.InputModalities...)
		r.models[name] = info
	}
}
