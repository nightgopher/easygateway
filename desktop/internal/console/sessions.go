package console

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/nightgopher/easygateway/desktop/internal/connection"
)

// 回填按游标分批：每批的归档条数（网关上限 2000），以及一次点击连扫的时间预算。
// 预算用完还没扫完时保留游标，再点一次从停下的地方继续。
const (
	backfillBatchLimit = 1000
	backfillBudget     = 45 * time.Second
)

const sessionDetailBusy = "正在读取会话"

// 会话列表一次读完全部：接口一页最多 500 条，而搜索只认已读取的行，停在第一页
// 时更早的会话既看不到也搜不到。读到预算为止，没读完的在页面上说明。
const (
	sessionPageSize   = 500
	sessionPageBudget = 5000
)

// loadAllSessions 把第一页之外的会话按页补齐。某一页读失败时保留已经读到的行：
// 页面照常展示，并按总数与已读条数的差额提示还有多少没读到。
func loadAllSessions(ctx context.Context, client *connection.Client, d *Sessions) {
	seen := make(map[string]bool, len(d.Sessions))
	for _, s := range d.Sessions {
		seen[s.Key] = true
	}
	for len(d.Sessions) < d.Total && len(d.Sessions) < sessionPageBudget {
		var page Sessions
		err := client.JSON(ctx, "GET", fmt.Sprintf("/sessions?limit=%d&offset=%d", sessionPageSize, len(d.Sessions)), nil, &page)
		if err != nil {
			return
		}
		// 按 key 去重：网关若不认 offset、把第一页原样再给一遍，这里加不进新行，
		// 循环随之停下，而不是把同一段会话重复塞进列表。
		added := 0
		for _, s := range page.Sessions {
			if !seen[s.Key] {
				seen[s.Key] = true
				d.Sessions = append(d.Sessions, s)
				added++
			}
		}
		if added == 0 {
			return
		}
	}
}

// sessionColumnsFor 给出会话表的列。「类型」列只在会话与对话同时出现时才有：
// 全是同一种时它每一行都一样，白占一列的宽度。
func sessionColumnsFor(sessions []Session) []ui.TableColumn {
	mixed := false
	for _, s := range sessions {
		if s.Kind == "conversation" {
			mixed = true
			break
		}
	}
	// 固定宽度的列加起来要给「会话」留出最小窗口下的一席：会话 ID 是这一表的
	// 主体，其余几列够放下数值就行。模型列放不下时省略，全文在提示气泡里。
	cols := []ui.TableColumn{
		{Title: "会话", MinWidth: 200},
		{Title: "请求", Width: 60, Sortable: true},
		{Title: "Tokens", Width: 80, Sortable: true},
		{Title: "错误", Width: 50},
		{Title: "模型", Width: 170, MinWidth: 110},
		{Title: "最近活动", Width: 90, Sortable: true},
	}
	if mixed {
		cols = append(cols[:1], append([]ui.TableColumn{{Title: "类型", Width: 64}}, cols[1:]...)...)
	}
	return cols
}

func (a *App) sessionsView(c *ui.Context) {
	if a.notLoaded(c) {
		return
	}
	theme := c.Theme()
	ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.SearchField(c, &a.sessionFilter).Label("搜索会话").Placeholder("搜索会话").Grow(1)
		ui.Button(c, "回填历史").Label("回填历史归档到会话索引").Disabled(a.busy != "" || !a.sessions.Enabled).OnClick(a.backfillSessions)
	})
	if !a.sessions.Enabled {
		empty(c, "会话索引不可用：网关没有开启持久化（SQLite 归档）。")
		return
	}
	muted(c, "按 "+strings.Join(a.sessionHeaders(), "、")+" 请求头归组；Pi 默认携带。")
	if note := a.sessionCountNote(); note != "" {
		muted(c, note)
	}
	if note := a.backfillNote(time.Now()); note != "" {
		muted(c, note)
	}
	filtered, changed := a.listViews.sessions.apply(a.sessions.Sessions, a.sessionFilter, sessionSearchText)
	if changed {
		a.sessionSelected = -1
		a.sessionTable = ui.ListState{}
	}
	if filtered.Len() == 0 {
		a.sessionsEmpty(c, filtered.Len() != len(a.sessions.Sessions))
		return
	}
	order := make([]int, filtered.Len())
	for i := range order {
		order[i] = i
	}
	if a.sessionSort.Column != "" {
		desc := a.sessionSort.Descending
		sort.SliceStable(order, func(i, j int) bool {
			x, y := filtered.At(order[i]), filtered.At(order[j])
			if desc {
				x, y = y, x
			}
			return sessionLess(x, y, a.sessionSort.Column)
		})
	}
	a.sessionTable.Sort = &a.sessionSort
	a.sessionTable.Selected = &a.sessionSelected
	// key 是行的纯身份：筛选或排序变化时选中状态跟随同一个会话。
	a.sessionTable.Key = func(i int) any { return filtered.At(order[i]).Key }
	now := time.Now()
	cols := sessionColumnsFor(a.sessions.Sessions)
	renderTable := func() {
		ui.Table(c, &a.sessionTable, cols, filtered.Len(), func(row, col int) {
			s := filtered.At(order[row])
			switch cols[col].Title {
			case "会话":
				ui.Text(c, sessionTitle(s.Key)).SingleLine()
			case "类型":
				ui.Text(c, sessionKindLabel(s.Kind)).SingleLine()
			case "请求":
				ui.Text(c, fmt.Sprint(s.Requests))
			case "Tokens":
				ui.Text(c, shortNumber(s.InputTokens+s.OutputTokens))
			case "错误":
				if s.ErrorRequests > 0 {
					ui.Text(c, fmt.Sprint(s.ErrorRequests)).TextColor(theme.Danger)
				} else {
					ui.Text(c, "0").TextColor(theme.TextMuted)
				}
			case "模型":
				models := strings.Join(s.Models, "、")
				ui.Text(c, models).SingleLine().Tooltip(models)
			case "最近活动":
				ui.Text(c, relativeTime(s.LastSeen, now)).SingleLine()
			}
		}).Grow(1).MinHeight(130)
	}
	if a.sessionSelected >= 0 && a.sessionSelected < len(order) {
		if a.sessionSplitHeight <= 0 {
			a.sessionSplitHeight = 360
		}
		session := filtered.At(order[a.sessionSelected])
		if session.Key != a.sessionDetailShown {
			// 换了一个会话：明细从顶部开始，不接着上一个的滚动位置。
			a.sessionDetailShown = session.Key
			a.sessionDetailScroll.Y = 0
		}
		ui.SplitVertical(c, &a.sessionSplitHeight, renderTable, func() { a.sessionDetailPanel(c, session) }).Grow(1)
		a.loadSessionDetail(session.Key)
		return
	}
	renderTable()
}

// sessionsEmpty 是会话页的空态：筛选无结果与从未有过会话是两回事，后者说明
// 哪些客户端会被识别，并给出回填入口。
func (a *App) sessionsEmpty(c *ui.Context, filtered bool) {
	if filtered {
		empty(c, "没有匹配的会话")
		return
	}
	card(c, func() {
		ui.Text(c, "还没有带会话标识的请求").Bold()
		muted(c, "Pi 发出的请求会带会话标识；其他客户端带上 "+strings.Join(a.sessionHeaders(), " 或 ")+" 请求头时也会按会话归组。升级前归档的请求需要回填一次才会出现。")
		ui.Row(c).Gap(8).Children(func() {
			ui.Button(c, "回填历史").Disabled(a.busy != "").OnClick(a.backfillSessions)
		})
	})
}

// sessionHeaders 返回网关认的会话标识请求头；旧版网关没给时用网关的固定约定。
func (a *App) sessionHeaders() []string {
	if len(a.sessions.SessionHeaders) == 0 {
		return []string{"X-Session-ID", "X-Conversation-ID", "x-session-affinity"}
	}
	return a.sessions.SessionHeaders
}

// sessionDetailPanel 渲染选中会话的请求明细。明细按需读取，读取中与读取失败
// 各有明确提示。
func (a *App) sessionDetailPanel(c *ui.Context, s Session) {
	theme := c.Theme()
	d := a.sessionDetail
	ui.Scroll(c).TrackScroll(&a.sessionDetailScroll).Grow(1).Gap(6).Padding(12).Background(theme.Surface).Radius(8).Selectable().Children(func() {
		ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, sessionTitle(s.Key)).Bold()
			chip(c, sessionKindLabel(s.Kind), theme.Accent)
			if s.Source != "" {
				chip(c, s.Source, theme.TextMuted)
			}
			ui.Spacer(c)
			if s.LastStatus != "" {
				requestStatus(c, s.LastStatus)
			}
		})
		meta(c, fmt.Sprintf("%d 次请求", s.Requests), "输入 "+shortNumber(s.InputTokens), "输出 "+shortNumber(s.OutputTokens)+" tokens",
			"首次 "+formatClock(s.FirstSeen), "最近 "+formatClock(s.LastSeen))
		if len(s.Models) > 0 {
			muted(c, "模型："+strings.Join(s.Models, "、"))
		}
		if len(s.Providers) > 0 {
			muted(c, "Provider："+strings.Join(s.Providers, "、"))
		}
		if d.Key != s.Key {
			// 详情尚未到手：读取中显示进度；其余情况（被别的任务占着）下一帧会重试。
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				if a.busy == sessionDetailBusy {
					ui.Spinner(c).Size(16, 16)
				}
				muted(c, "正在读取请求明细…")
			})
			return
		}
		if d.Error != "" {
			ui.Text(c, "请求明细读取失败："+d.Error).TextColor(theme.Danger).Selectable()
			muted(c, "点右上角「刷新」或重新选择会话再试。")
			return
		}
		if len(d.Requests) == 0 {
			muted(c, "没有请求明细。")
			return
		}
		muted(c, "请求明细（按时间顺序，最多 200 条）")
		for _, r := range d.Requests {
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Text(c, formatClock(r.Timestamp)).Width(120).SingleLine()
				ui.Text(c, r.Model).Grow(1).MinWidth(0).SingleLine()
				muted(c, r.Provider)
				requestStatus(c, r.Status)
				if r.StatusCode > 0 {
					muted(c, fmt.Sprintf("HTTP %d", r.StatusCode))
				}
				muted(c, "入 "+shortNumber(r.InputTokens)+" / 出 "+shortNumber(r.OutputTokens))
			})
		}
	})
}

// loadSessionDetail 在详情面板指向的会话还没有明细时读取它。请求进行中时 work
// 自己会拒绝，不会重复发起；被取消的读取不会被应用，下一次渲染会重新读取。
// 读取失败也要记下这个 key（错误显示在面板里），否则每一帧都会重试一次。
// 注意 work 出错时不执行完成回调，所以失败必须在任务内部处理。
func (a *App) loadSessionDetail(key string) {
	if key == "" || key == a.sessionDetail.Key || a.busy != "" {
		return
	}
	a.work(sessionDetailBusy, 35*time.Second, func(ctx context.Context, c *connection.Client) (func(), error) {
		detail := SessionDetail{Key: key}
		if err := c.JSON(ctx, "GET", "/sessions/"+url.PathEscape(key), nil, &detail); err != nil {
			detail = SessionDetail{Key: key, Error: err.Error()}
		}
		return func() { a.sessionDetail = detail }, nil
	})
}

// backfillSessions 把历史归档补进会话索引。网关按游标分批，这里连续推进到扫完
// 或用完时间预算。新归档在落库时就会进索引，所以游标只需要往前推，不用从头再来。
// 中途出错时保留已经推进的游标，错误显示在页面上而不是丢掉进度。
func (a *App) backfillSessions() {
	cursor := a.sessionBackfill.NextID
	a.work("正在回填会话索引", backfillBudget+30*time.Second, func(ctx context.Context, c *connection.Client) (func(), error) {
		progress := SessionBackfill{NextID: cursor}
		deadline := time.Now().Add(backfillBudget)
		for {
			var batch SessionBackfill
			body := map[string]any{"after_id": progress.NextID, "limit": backfillBatchLimit}
			if err := c.JSON(ctx, "POST", "/sessions/backfill", body, &batch); err != nil {
				return func() {
					a.sessionBackfill = progress
					a.reload()
					a.problem = "回填中断：" + err.Error() + "。已回填的部分已保留，再次点击会从停下的地方继续。"
				}, nil
			}
			progress.Scanned += batch.Scanned
			progress.Indexed += batch.Indexed
			progress.NextID, progress.Done = batch.NextID, batch.Done
			progress.At = time.Now()
			if batch.Done || batch.Scanned == 0 || time.Now().After(deadline) {
				break
			}
		}
		return func() {
			a.sessionBackfill = progress
			a.reload()
			if progress.Done {
				a.notice = "历史归档已全部建立会话索引"
			} else {
				a.notice = "已回填一批历史归档；还有更早的记录没处理，可再次点击继续"
			}
		}, nil
	})
}

// sessionCountNote 在会话没有全部读到时说明差额：网关报的总数比列表里的多，
// 就有更早的会话既看不到也搜不到，不能让人以为列表就是全部。
func (a *App) sessionCountNote() string {
	loaded := len(a.sessions.Sessions)
	if a.sessions.Total <= loaded {
		return ""
	}
	total, got := shortNumber(int64(a.sessions.Total)), shortNumber(int64(loaded))
	if loaded >= sessionPageBudget {
		return fmt.Sprintf("共 %s 个会话，只读取了最近 %s 个。", total, got)
	}
	return fmt.Sprintf("共 %s 个会话，已读取 %s 个，其余没有读到；点「刷新」重试。", total, got)
}

// backfillNote 汇报最近一次回填的结果；从没回填过时返回空。
func (a *App) backfillNote(now time.Time) string {
	if a.sessionBackfill.At.IsZero() {
		return ""
	}
	note := fmt.Sprintf("上次回填（%s）：扫描 %s 条归档，新索引 %s 条",
		relativeTime(a.sessionBackfill.At, now), shortNumber(int64(a.sessionBackfill.Scanned)), shortNumber(int64(a.sessionBackfill.Indexed)))
	if !a.sessionBackfill.Done {
		note += "；历史记录还没扫完，再点「回填历史」会从停下的地方继续"
	}
	return note + "。"
}

// sessionLess 比较会话表两行在某一列下的先后；只支持标了可排序的三列。
func sessionLess(x, y Session, column string) bool {
	switch column {
	case "请求":
		return x.Requests < y.Requests
	case "Tokens":
		return x.InputTokens+x.OutputTokens < y.InputTokens+y.OutputTokens
	case "最近活动":
		return x.LastSeen.Before(y.LastSeen)
	}
	return false
}

// sessionTitle 去掉 key 的类型前缀，只留会话 ID 的前 24 个字。
func sessionTitle(key string) string {
	id := key
	if _, rest, found := strings.Cut(key, ":"); found {
		id = rest
	}
	runes := []rune(id)
	if len(runes) > 24 {
		return string(runes[:24]) + "…"
	}
	return id
}

func sessionKindLabel(kind string) string {
	if kind == "conversation" {
		return "对话"
	}
	return "会话"
}

// requestStatus 是归档状态（completed / interrupted / error）的中文标签。
func requestStatus(c *ui.Context, value string) {
	color := c.Theme().TextMuted
	text := value
	switch value {
	case "completed":
		text, color = "完成", okGreen
	case "interrupted":
		text, color = "中断", c.Theme().Accent
	case "error":
		text, color = "错误", c.Theme().Danger
	}
	chip(c, text, color)
}

// formatClock 把时间显示为本机时区的「月-日 时:分:秒」。
func formatClock(t time.Time) string {
	return t.Local().Format("01-02 15:04:05")
}
