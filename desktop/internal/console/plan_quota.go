package console

import (
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
)

// quotaLevels 是套餐已用占比的警示线：超过 70% 提醒，超过 90% 告警。
var quotaLevels = ui.MeterLevels{Warning: 70, Critical: 90}

// planQuotaCard 在概览里展示套餐额度窗口（/quotas）。网关没有套餐来源、或是
// 旧版网关没有这个端点时（planQuotas 为空）整卡不出现。
func (a *App) planQuotaCard(c *ui.Context) {
	if len(a.planQuotas.Quotas) == 0 {
		return
	}
	now := time.Now()
	card(c, func() {
		ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "套餐额度").FontSize(16).Bold()
			ui.Spacer(c)
			ui.Button(c, "立即读取").Label("立即读取套餐额度").Disabled(a.busy != "").OnClick(func() {
				a.mutate("正在读取额度", "POST", "/quotas/refresh", nil)
			})
		})
		for _, entry := range a.planQuotas.Quotas {
			a.planQuotaEntry(c, entry, now)
		}
		if note := quotaFreshness(a.planQuotas.Status, now); note != "" {
			muted(c, note)
		}
	})
}

// planQuotaEntry 渲染一个 provider 的额度：名称与套餐档位，下接每个窗口的
// 用量条。读取失败或尚未读取时如实说明，不画空条冒充 0%。
func (a *App) planQuotaEntry(c *ui.Context, entry PlanQuotaEntry, now time.Time) {
	theme := c.Theme()
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Text(c, entry.Provider).Bold()
		if entry.Plan != "" {
			chip(c, entry.Plan, theme.Accent)
		}
	})
	switch {
	case entry.Error != "":
		ui.Text(c, "读取失败："+entry.Error).TextColor(theme.Danger).Selectable()
	case entry.FetchedAt.IsZero():
		muted(c, "尚未读取：网关启动后稍等片刻会自动读取，也可以点「立即读取」。")
	case len(entry.Windows) == 0:
		muted(c, "上游没有返回额度窗口。")
	}
	for _, w := range entry.Windows {
		ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, w.Label).Width(110).SingleLine()
			if w.Percentage == nil {
				muted(c, "上游未给出占比")
				return
			}
			used := fmt.Sprintf("已用 %.1f%%", *w.Percentage)
			ui.Meter(c, *w.Percentage, 0, 100, &quotaLevels).Label(w.Label + " " + used).Grow(1).MinWidth(0)
			ui.Text(c, fmt.Sprintf("%.1f%%", *w.Percentage)).FontSize(12).Width(52).SingleLine()
			ui.Text(c, quotaResetNote(w, now)).FontSize(12).TextColor(theme.TextMuted).SingleLine()
		})
	}
}

// quotaResetNote 是用量条右侧的说明：什么时候重置；上游没给重置时间就留空。
func quotaResetNote(w PlanQuotaWindow, now time.Time) string {
	if w.ResetsAt == nil || w.ResetsAt.IsZero() {
		return "重置时间未知"
	}
	return untilText(*w.ResetsAt, now) + "重置"
}

// quotaFreshness 说明额度数据多久了、下次何时刷新；从没读取过时只说节奏。
func quotaFreshness(s PlanQuotaStatus, now time.Time) string {
	if s.IntervalSeconds <= 0 {
		if s.LastRefreshAt == nil {
			return "自动读取已关闭，需要时点「立即读取」。"
		}
		return "自动读取已关闭；上次读取于 " + relativeTime(*s.LastRefreshAt, now) + "。"
	}
	note := "每 " + intervalText(s.IntervalSeconds) + "自动读取"
	if s.LastRefreshAt != nil {
		note += "，上次 " + relativeTime(*s.LastRefreshAt, now)
	}
	if s.NextRefreshAt != nil {
		note += "，下次 " + untilText(*s.NextRefreshAt, now)
	}
	return note + "。"
}

func intervalText(seconds int) string {
	if seconds%60 == 0 {
		return fmt.Sprintf("%d 分钟", seconds/60)
	}
	return fmt.Sprintf("%d 秒", seconds)
}

// relativeTime 把过去的时间说成「3 分钟前」；超过一周直接给日期。
func relativeTime(t, now time.Time) string {
	switch d := now.Sub(t); {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%d 天前", int(d.Hours()/24))
	}
	return t.Local().Format("1月2日 15:04")
}

// untilText 把将来的时间说成「约 3 小时后」；超过一天给出具体时间。
func untilText(at, now time.Time) string {
	switch d := at.Sub(now); {
	case d <= 0:
		return "即将"
	case d < time.Minute:
		return "1 分钟后"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟后", ceilUnit(d, time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("约 %d 小时后", ceilUnit(d, time.Hour))
	}
	return at.Local().Format("1月2日 15:04")
}

func ceilUnit(d, unit time.Duration) int {
	n := int(d / unit)
	if d%unit != 0 {
		n++
	}
	return n
}
