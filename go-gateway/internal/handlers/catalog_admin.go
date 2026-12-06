package handlers

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/nightgopher/easygateway/internal/modelcatalog"
	"github.com/nightgopher/easygateway/internal/provider"
)

// CatalogRefresher 重新拉取 models.dev 目录并替换当前目录。
type CatalogRefresher interface {
	Refresh(ctx context.Context) (modelcatalog.SourceInfo, error)
}

// CatalogReloader 提供生效中的配置，并在目录刷新后把配置重新应用一次。
type CatalogReloader interface {
	AppliedConfig() *provider.ProvidersConfig
	Reload() (provider.ConfigReloadStatus, error)
}

// CatalogHandler 提供模型目录（models.dev）的状态查询与手动刷新。目录只用来补全
// providers.yaml 里留空的模型元数据，所以这里只读不写配置文件。
type CatalogHandler struct {
	catalog  CatalogRefresher
	reloader CatalogReloader
}

// NewCatalogHandler 创建目录 handler。
func NewCatalogHandler(catalog CatalogRefresher, reloader CatalogReloader) *CatalogHandler {
	return &CatalogHandler{catalog: catalog, reloader: reloader}
}

func (h *CatalogHandler) report() provider.ModelCatalogStatus {
	cfg := h.reloader.AppliedConfig()
	if cfg == nil {
		cfg = &provider.ProvidersConfig{}
	}
	return provider.ModelCatalogReport(cfg)
}

// HandleInfo GET /admin/models/catalog 返回目录来源与每个 provider 的绑定情况：
// 绑到了目录里的哪个条目、是显式绑定还是按地址推断、有多少模型能查到。
func (h *CatalogHandler) HandleInfo(c *gin.Context) {
	c.JSON(http.StatusOK, h.report())
}

// HandleRefresh POST /admin/models/catalog/refresh 拉取最新目录并重新加载配置，
// 让补全结果立即生效。目录刷新失败时保留旧目录并返回 502；目录刷新成功但
// 配置重新加载失败时返回新目录与 reload_error（此时补全结果尚未生效）。
func (h *CatalogHandler) HandleRefresh(c *gin.Context) {
	if _, err := h.catalog.Refresh(c.Request.Context()); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "refresh model catalog: " + err.Error()})
		return
	}
	report := h.report()
	if _, err := h.reloader.Reload(); err != nil {
		report.ReloadError = err.Error()
	}
	c.JSON(http.StatusOK, report)
}
