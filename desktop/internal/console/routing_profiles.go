package console

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/nightgopher/easygateway/desktop/internal/connection"
)

// routingProfileBar 是模型页的「方案」入口：把一组回退顺序存成具名快照，之后一键
// 切换。没有方案、也没有多档路由时整块不出现。压在工具条里，每个方案占一行：
// 模型页的主体是模型列表，入口在最小窗口里不该占掉首屏的三分之一。
func (a *App) routingProfileBar(c *ui.Context) {
	chains := currentChains(a.routes, a.models)
	if len(a.routingProfiles) == 0 && len(chains) == 0 {
		return
	}
	theme := c.Theme()
	bar(c, func() {
		summary := chainSummary(chains)
		if len(chains) > 0 {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "方案").Bold()
				// 回退链可能很长：这一行放不下就省略，全文与方案的说明在提示气泡里。
				ui.Text(c, "当前回退顺序："+summary).Grow(1).MinWidth(0).SingleLine().TextColor(theme.TextMuted).
					Tooltip("方案是一组回退顺序的快照。切换后立即生效并写回 providers.yaml，不改动其他单 Provider 的模型。\n当前回退顺序：" + summary)
				ui.TextInput(c, &a.profileDraft).Label("方案名称").Placeholder("新方案的名称").Width(170).Disabled(a.busy != "")
				ui.Button(c, "存为方案").Disabled(a.busy != "").OnClick(func() { a.saveRoutingProfile(a.profileDraft, chains) })
			})
		} else {
			ui.Text(c, "方案").Bold()
		}
		for _, p := range a.routingProfiles {
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Text(c, p.Name).Bold()
				if p.Active {
					chip(c, "生效中", theme.Accent)
				}
				ui.Text(c, chainSummary(p.Chains)).Grow(1).MinWidth(0).SingleLine().TextColor(theme.TextMuted).Tooltip(chainSummary(p.Chains))
				if !p.Active {
					ui.Button(c, "切换").Label("切换到方案 " + p.Name).Disabled(a.busy != "").OnClick(func() {
						a.mutate("正在切换方案", "POST", "/profiles/"+url.PathEscape(p.Name)+"/apply", nil)
					})
				}
				ui.Button(c, "删除").Label("删除方案 " + p.Name).Disabled(a.busy != "").OnClick(func() { a.confirmDeleteProfile(p.Name) })
			})
		}
	})
}

// saveRoutingProfile 把当前的多档回退顺序存成方案；保存不切换当前路由。
func (a *App) saveRoutingProfile(raw string, chains map[string][]string) {
	name, problem := profileName(raw)
	if problem != "" {
		a.problem = problem
		return
	}
	a.work("正在保存方案", 60*time.Second, func(ctx context.Context, c *connection.Client) (func(), error) {
		err := c.JSON(ctx, "PUT", "/profiles/"+url.PathEscape(name), map[string]any{"chains": chains}, nil)
		return func() { a.profileDraft = ""; a.reload(); a.notice = "方案已保存" }, err
	})
}

// confirmDeleteProfile 删除前确认：删的是快照，当前生效的路由不受影响。
func (a *App) confirmDeleteProfile(name string) {
	a.editorTitle = "删除方案「" + name + "」？只删除这份快照，当前生效的路由不受影响。"
	a.deleteAction = func() { a.mutate("正在删除方案", "DELETE", "/profiles/"+url.PathEscape(name), nil) }
	a.deleteOpen = true
}

// currentChains 汇总当前的多档回退链（模型 → Provider 顺序），与 routeOrderFor
// 取同一份数据。单 Provider 的模型没有回退顺序可调，不进方案。
func currentChains(routes []Route, models []Model) map[string][]string {
	chains := map[string][]string{}
	routed := map[string]bool{}
	for _, r := range routes {
		routed[r.Model] = true
		if names := routeProviderNames(r); len(names) > 1 {
			chains[r.Model] = names
		}
	}
	for _, m := range models {
		if !routed[m.Name] && len(m.Providers) > 1 {
			chains[m.Name] = append([]string(nil), m.Providers...)
		}
	}
	return chains
}

func routeProviderNames(r Route) []string {
	names := make([]string, 0, len(r.Providers))
	for _, p := range r.Providers {
		names = append(names, p.Name)
	}
	return names
}

// chainSummary 把一组链写成「coding：glm → gpt；image：a → b」。链名按字典序，
// 同一份方案每次的说明都一样。
func chainSummary(chains map[string][]string) string {
	names := make([]string, 0, len(chains))
	for name := range chains {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"："+strings.Join(chains[name], " → "))
	}
	return strings.Join(parts, "；")
}

// profileName 校验方案名：不能为空、不能太长、不能带斜杠（名字会进 URL 路径）。
// 返回去掉首尾空白后的名字；不合法时返回原因。
func profileName(raw string) (string, string) {
	name := strings.TrimSpace(raw)
	switch {
	case name == "":
		return "", "请先填写方案名称。"
	case strings.ContainsAny(name, `/\`):
		return "", "方案名称不能包含斜杠。"
	case len([]rune(name)) > 40:
		return "", "方案名称不能超过 40 个字。"
	}
	return name, ""
}
