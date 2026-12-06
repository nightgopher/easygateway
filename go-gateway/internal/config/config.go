package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
	"github.com/nightgopher/easygateway/internal/archive"
	"github.com/nightgopher/easygateway/internal/assistant"
	"github.com/nightgopher/easygateway/internal/memory"
)

// Config 应用全局配置
type Config struct {
	Port               int
	LogLevel           string
	MasterKey          string
	AdminToken         string // 独立的管理端点 token（可选）
	GLMAPIKey          string
	CopilotToken       string // GitHub Copilot token（短期有效，需要定期刷新）
	CopilotGithubToken string // GitHub OAuth token（用于刷新 Copilot token）
	DeepVEnabled       bool   // DeepV Server（EasyCode/DeepVCode）是否启用
	DeepVWorkDir       string // DeepV 工作目录（用于获取 Git 信息）
	HTTPProxy          string // HTTP 代理地址（如 http://127.0.0.1:7890，用于访问 ChatGPT）
	ChatGPTAuthFile    string // ChatGPT/Pi OAuth auth.json 路径（可选）
	// DisabledChannelLogin 禁用登录入口的渠道名（EASYGATEWAY_DISABLE_CHANNEL_LOGIN，
	// 逗号分隔）。渠道仍会出现在 /admin/channels（登录态可见、可登出），但管理面板
	// 不再提供登录按钮。用于额度改由伴生网关统一供给的渠道（如 workbuddy）。
	DisabledChannelLogin        []string
	Env                         string
	CircuitFailureThreshold     int
	CircuitRecoverySeconds      int
	CircuitSuccessThreshold     int
	FirstOutputSeconds          int
	ReasoningFirstOutputSeconds int
	StreamIdleSeconds           int
	AttemptSeconds              int
	FallbackWaitSeconds         int
	RateLimitInitialSeconds     int
	RateLimitMaxSeconds         int
	ModelHealthTTLSeconds       int
	ModelHealthIntervalSeconds  int
	ModelHealthProbeAnonymous   bool
	// PlanQuotaIntervalSeconds 是套餐额度窗口的刷新间隔（秒）；小于等于 0 表示不在
	// 后台轮询，只响应管理端的手动刷新。
	PlanQuotaIntervalSeconds int
	// ModelCatalogURL 是 models.dev 模型元数据目录的地址，目录只用来补全 providers.yaml
	// 里留空的能力、模态、token 上限与单价。显式设为空表示不联网，只用磁盘缓存或
	// 编译期内嵌的快照。
	ModelCatalogURL string
	// ModelCatalogProxy 是刷新目录时的出口声明（"" / direct / 绝对 URL），语义同
	// providers.yaml 里 provider 的 proxy 字段。
	ModelCatalogProxy  string
	StatsRetentionDays int // daily_stats 保留天数（独立于 request_logs）
	// MaxRequestBodyMB caps the three protocol entry points. 0 falls back to
	// handlers.DefaultMaxRequestBodyBytes so an unset .env keeps the default.
	MaxRequestBodyMB int
	// TrustedProxies lists the reverse proxies whose X-Forwarded-For may be
	// believed. Empty means trust nobody: ClientIP() returns the socket peer,
	// which is what makes the auth failure limiter and request logs trustworthy.
	TrustedProxies []string
	Archive        archive.Config
	Memory         memory.Config
	Assistant      assistant.Config
}

// Load 从环境变量加载配置
func Load() (*Config, error) {
	_ = godotenv.Load()

	cfg := &Config{
		Port:                        getEnvInt("PORT", 4001),
		LogLevel:                    getEnv("LOG_LEVEL", "info"),
		MasterKey:                   getEnvAny("EASYGATEWAY_MASTER_KEY", "LITELLM_MASTER_KEY"),
		AdminToken:                  getEnv("ADMIN_TOKEN", ""),
		GLMAPIKey:                   getEnv("GLM_API_KEY", ""),
		CopilotToken:                getEnv("COPILOT_TOKEN", ""),
		CopilotGithubToken:          getEnv("COPILOT_GITHUB_TOKEN", ""),
		DeepVEnabled:                getEnvBool("DEEPV_ENABLED", false),
		DeepVWorkDir:                getEnv("DEEPV_WORK_DIR", ""),
		HTTPProxy:                   getEnv("HTTP_PROXY", ""),
		ChatGPTAuthFile:             getEnv("CHATGPT_AUTH_FILE", ""),
		DisabledChannelLogin:        getEnvList("EASYGATEWAY_DISABLE_CHANNEL_LOGIN"),
		Env:                         getEnv("ENV", "development"),
		CircuitFailureThreshold:     getEnvInt("CIRCUIT_FAILURE_THRESHOLD", 3),
		CircuitRecoverySeconds:      getEnvInt("CIRCUIT_RECOVERY_SECONDS", 30),
		CircuitSuccessThreshold:     getEnvInt("CIRCUIT_SUCCESS_THRESHOLD", 1),
		FirstOutputSeconds:          getEnvInt("ROUTING_FIRST_OUTPUT_SECONDS", 15),
		ReasoningFirstOutputSeconds: getEnvInt("ROUTING_REASONING_FIRST_OUTPUT_SECONDS", 120),
		StreamIdleSeconds:           getEnvInt("ROUTING_STREAM_IDLE_SECONDS", 30),
		AttemptSeconds:              getEnvInt("ROUTING_ATTEMPT_SECONDS", 30),
		FallbackWaitSeconds:         getEnvInt("ROUTING_FALLBACK_WAIT_SECONDS", 180),
		RateLimitInitialSeconds:     getEnvInt("RATE_LIMIT_INITIAL_SECONDS", 30),
		RateLimitMaxSeconds:         getEnvInt("RATE_LIMIT_MAX_SECONDS", 300),
		ModelHealthTTLSeconds:       getEnvInt("MODEL_HEALTH_TTL_SECONDS", 900),
		StatsRetentionDays:          getEnvInt("STATS_RETENTION_DAYS", 365),
		ModelHealthIntervalSeconds:  getEnvInt("MODEL_HEALTH_INTERVAL_SECONDS", 0),
		ModelHealthProbeAnonymous:   getEnvBool("MODEL_HEALTH_PROBE_ANONYMOUS", false),
		PlanQuotaIntervalSeconds:    getEnvInt("PLAN_QUOTA_INTERVAL_SECONDS", 600),
		ModelCatalogURL:             getEnvAllowEmpty("MODEL_CATALOG_URL", "https://models.dev/api.json"),
		ModelCatalogProxy:           getEnv("MODEL_CATALOG_PROXY", ""),
		MaxRequestBodyMB:            getEnvInt("MAX_REQUEST_BODY_MB", 0),
		TrustedProxies:              getEnvList("TRUSTED_PROXIES"),
		Archive:                     loadArchiveConfig(),
		Memory:                      loadMemoryConfig(),
		Assistant:                   loadAssistantConfig(),
	}

	if cfg.MasterKey == "" {
		return nil, fmt.Errorf("EASYGATEWAY_MASTER_KEY (or the legacy LITELLM_MASTER_KEY alias) is required")
	}

	return cfg, nil
}

// getEnvAny returns the first non-empty variable among keys. The legacy
// LITELLM_MASTER_KEY alias keeps pre-rename deployments authenticating.
func getEnvAny(keys ...string) string {
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return ""
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// getEnvAllowEmpty 与 getEnv 的区别是显式的空值也算设置：用于「留空即关闭」的开关。
func getEnvAllowEmpty(key, defaultValue string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return defaultValue
}

func getEnvInt(key string, defaultValue int) int {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	intVal, err := strconv.Atoi(value)
	if err != nil {
		return defaultValue
	}
	return intVal
}

func getEnvBool(key string, defaultValue bool) bool {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}
	return strings.ToLower(value) == "true" || value == "1"
}

// getEnvList 解析逗号分隔的字符串列表；空白段与首尾空格会被剔除，全部为空时返回 nil。
func getEnvList(key string) []string {
	var out []string
	for _, item := range strings.Split(os.Getenv(key), ",") {
		if item = strings.ToLower(strings.TrimSpace(item)); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// loadArchiveConfig reads the three ARCHIVE_* environment variables. Missing
// or invalid values fall back to archive.DefaultConfig, so the gateway is
// always safe to start even with an incomplete .env.
func loadArchiveConfig() archive.Config {
	cfg := archive.DefaultConfig()
	cfg.Enabled = getEnvBool("ARCHIVE_ENABLED", false)
	cfg.MaxBodyKB = getEnvInt("ARCHIVE_MAX_BODY_KB", cfg.MaxBodyKB)
	cfg.RetentionDays = getEnvInt("ARCHIVE_RETENTION_DAYS", cfg.RetentionDays)
	return cfg
}

// loadMemoryConfig reads MEMORY_* environment variables. Missing or invalid
// values fall back to memory.DefaultConfig, so the gateway is always safe to
// start even with an incomplete .env.
func loadMemoryConfig() memory.Config {
	cfg := memory.DefaultConfig()
	cfg.Enabled = getEnvBool("MEMORY_ENABLED", false)
	return cfg
}

// loadAssistantConfig reads ASSISTANT_* environment variables. The resident
// assistant is disabled unless ASSISTANT_ENABLED=true and ASSISTANT_MODEL is
// set — a model id from the gateway's own /v1/models catalog.
func loadAssistantConfig() assistant.Config {
	cfg := assistant.Config{Enabled: false}
	cfg.Enabled = getEnvBool("ASSISTANT_ENABLED", false) && getEnv("ASSISTANT_MODEL", "") != ""
	cfg.Model = getEnv("ASSISTANT_MODEL", "")
	cfg.BaseURL = getEnv("ASSISTANT_BASE_URL", "")
	cfg.APIKey = getEnv("ASSISTANT_API_KEY", "")
	return cfg
}
