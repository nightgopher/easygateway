package main

import (
	"log"
	"path/filepath"
	"time"

	"github.com/nightgopher/easygateway/internal/catalogservice"
	"github.com/nightgopher/easygateway/internal/config"
	"github.com/nightgopher/easygateway/internal/modelcatalog"
	"github.com/nightgopher/easygateway/internal/provider"
)

// modelCatalogInitialDelay 是启动后到首轮目录刷新的最短等待时间。
const modelCatalogInitialDelay = 60 * time.Second

// setupModelCatalog 装载 models.dev 目录并交给配置层。必须在 providers.yaml 首次
// 加载之前调用，否则第一批 provider 构造时拿不到补全的模型元数据。
//
// 目录只是「锦上添花」：装载失败时记一条日志、停用补全，启动照常进行；只有出口
// 声明本身写错了（MODEL_CATALOG_PROXY 非法）才视为配置错误。
func setupModelCatalog(cfg *config.Config, reloader *provider.ConfigReloader, logger *log.Logger) *catalogservice.Service {
	service, err := catalogservice.New(catalogservice.Options{
		CachePath:    filepath.Join(defaultGatewayHome(), catalogservice.CacheFile),
		FetchURL:     cfg.ModelCatalogURL,
		Proxy:        cfg.ModelCatalogProxy,
		RefreshEvery: catalogservice.DefaultRefreshInterval,
		AfterRefresh: func(info modelcatalog.SourceInfo) {
			// 后台刷新来的新目录可能改变补全结果：重新加载一次配置让它立即生效。
			// （手动刷新由管理接口自己重新加载，这里不重复。）加载失败时
			// 运行中的配置保持不变，下一次配置热加载自然会用上新目录。
			if _, err := reloader.Reload(); err != nil {
				logger.Printf("Model catalog refreshed but configuration reload failed: %v", err)
				return
			}
			logger.Printf("Model catalog refreshed (%s): %d providers, %d models", info.Source, info.Providers, info.Models)
		},
		Logger: logger,
	})
	if err != nil {
		logger.Fatalf("Invalid MODEL_CATALOG_PROXY: %v", err)
	}
	if info, err := service.Load(); err != nil {
		logger.Printf("Model catalog unavailable, model metadata will not be filled in: %v", err)
	} else {
		logger.Printf("Model catalog loaded (%s): %d providers, %d models, fetched %s",
			info.Source, info.Providers, info.Models, info.FetchedAt.Format(time.RFC3339))
	}
	return service
}
