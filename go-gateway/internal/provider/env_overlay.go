package provider

import (
	"os"
	"sync"
)

// envOverlay 是 .env 文件最近一次成功读取到的内容。进程启动时 godotenv.Load 把 .env
// 读进进程环境，之后不再读；而热加载只重读 providers.yaml。于是 gateway provider add
// 新写入的 key、或刚轮换过的 key，运行中的网关永远看不到，必须重启。ConfigReloader
// 在每次 Reload 前刷新这份覆盖层，providerAPIKeyFromEnv 取值时进程环境优先、其次才是它。
var envOverlay struct {
	sync.RWMutex
	values map[string]string
}

// SetEnvOverlay 替换 .env 覆盖层；nil 或空映射表示没有 .env。入参会被复制，调用方
// 之后修改原映射不影响覆盖层。
func SetEnvOverlay(values map[string]string) {
	envOverlay.Lock()
	defer envOverlay.Unlock()
	if len(values) == 0 {
		envOverlay.values = nil
		return
	}
	copied := make(map[string]string, len(values))
	for key, value := range values {
		copied[key] = value
	}
	envOverlay.values = copied
}

// envValue 返回环境变量的当前值，优先级与启动时 godotenv.Load 一致：进程环境里已经
// 存在的变量（launchd、容器或 shell 注入）优先，.env 不能改写它；否则取 .env 的最新
// 内容。第二个返回值表示该变量是否有定义。
func envValue(key string) (string, bool) {
	if value, ok := os.LookupEnv(key); ok {
		return value, true
	}
	envOverlay.RLock()
	defer envOverlay.RUnlock()
	value, ok := envOverlay.values[key]
	return value, ok
}
