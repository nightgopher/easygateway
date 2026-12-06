package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/nightgopher/easygateway/internal/provider"
)

// ProfileHandler 管理命名方案。方案是若干条链的顺序快照：客户端只调用链名，切换
// 方案就是把方案的链写回 chains 并热加载，不需要改任何客户端配置。
type ProfileHandler struct {
	reloader *provider.ConfigReloader
}

// NewProfileHandler 创建方案管理 handler。
func NewProfileHandler(reloader *provider.ConfigReloader) *ProfileHandler {
	return &ProfileHandler{reloader: reloader}
}

type profileSaveRequest struct {
	Chains map[string][]string `json:"chains"`
}

func (h *ProfileHandler) writeError(c *gin.Context, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, provider.ErrProfileNotFound) {
		status = http.StatusNotFound
	}
	c.JSON(status, gin.H{"error": err.Error()})
}

func (h *ProfileHandler) respond(c *gin.Context, applied string) {
	profiles := h.reloader.Profiles()
	if profiles == nil {
		profiles = []provider.Profile{}
	}
	payload := gin.H{"profiles": profiles, "active": h.reloader.ActiveProfile(), "total": len(profiles)}
	if applied != "" {
		payload["applied"] = applied
	}
	c.JSON(http.StatusOK, payload)
}

// HandleList GET /admin/profiles 返回全部方案、哪个处于激活状态。
func (h *ProfileHandler) HandleList(c *gin.Context) {
	h.respond(c, "")
}

// HandleSave PUT /admin/profiles/:name 新建或覆盖一个方案，请求体
// {"chains": {"<链名>": ["<provider 实例>", ...]}}。保存不切换当前链。
func (h *ProfileHandler) HandleSave(c *gin.Context) {
	var request profileSaveRequest
	if err := c.ShouldBindJSON(&request); err != nil || len(request.Chains) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "chains must be an object mapping chain names to provider arrays"})
		return
	}
	if err := h.reloader.SaveProfile(c.Param("name"), request.Chains); err != nil {
		h.writeError(c, err)
		return
	}
	h.respond(c, "")
}

// HandleApply POST /admin/profiles/:name/apply 切换到方案并立即生效。
func (h *ProfileHandler) HandleApply(c *gin.Context) {
	name := c.Param("name")
	if err := h.reloader.ApplyProfile(name); err != nil {
		h.writeError(c, err)
		return
	}
	h.respond(c, name)
}

// HandleDelete DELETE /admin/profiles/:name 删除方案，当前生效的链不受影响。
func (h *ProfileHandler) HandleDelete(c *gin.Context) {
	if err := h.reloader.DeleteProfile(c.Param("name")); err != nil {
		h.writeError(c, err)
		return
	}
	h.respond(c, "")
}
