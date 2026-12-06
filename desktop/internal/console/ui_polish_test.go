package console

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/nightgopher/easygateway/desktop/internal/connection"
)

// 概览的「上游健康」默认只列在线、异常和有请求的上游；安静的收进开关里。
// 搜索时一律搜全部，并且认状态的中文标签。
func TestOverviewHidesQuietProvidersUntilAsked(t *testing.T) {
	a, q, _ := fixture(t)
	a.page = "overview"
	a.reload()
	await(t, a, q)
	a.dashboard = Dashboard{Providers: []Provider{
		{Name: "glm-5.3", Status: "online"},
		{Name: "bge-m3", Status: "unknown"},
		{Name: "kimi", Status: "offline"},
		{Name: "deepseek", Status: "unknown", Requests: 3},
		{Name: "qwen", Status: "unknown"},
	}}
	tt := ui.NewTester(a.View, 1100, 900)
	tt.Frame()
	for _, name := range []string{"glm-5.3", "kimi", "deepseek"} {
		if !tt.HasText(name) {
			t.Fatalf("notable provider %q missing", name)
		}
	}
	for _, name := range []string{"bge-m3", "qwen"} {
		if tt.HasText(name) {
			t.Fatalf("quiet provider %q listed by default", name)
		}
	}
	if !tt.HasText("显示全部 5 个") {
		t.Fatal("toggle does not report how many are hidden")
	}
	click(t, tt, "显示全部 5 个")
	tt.Frame()
	if !tt.HasText("bge-m3") || !tt.HasText("qwen") || !tt.HasText("只看在线与异常") {
		t.Fatal("show-all did not list every provider")
	}
	click(t, tt, "只看在线与异常")
	tt.Frame()
	if tt.HasText("bge-m3") {
		t.Fatal("toggle back did not hide quiet providers")
	}
	// 搜索绕过默认收起，并按中文标签匹配状态。
	a.overviewFilter = "离线"
	tt.Frame()
	if !tt.HasText("kimi") || tt.HasText("glm-5.3") || tt.HasText("bge-m3") {
		t.Fatal("search by status label did not filter to the offline provider")
	}
	a.overviewFilter = "qwen"
	tt.Frame()
	if !tt.HasText("qwen") {
		t.Fatal("search did not cover hidden providers")
	}
	a.overviewFilter = "没有这个"
	tt.Frame()
	if !tt.HasText("没有匹配的 Provider") {
		t.Fatal("missing empty state for a search without matches")
	}
	// 切换网关后收起状态复位：上个网关的展示偏好不带过来。
	a.overviewShowAll = true
	a.resetHost()
	if a.overviewShowAll {
		t.Fatal("show-all preference survived a host reset")
	}
}

// 趋势范围开关在趋势卡里：选「近 30 天」按新的天数重新读取。
func TestOverviewTrendRangeControlReloads(t *testing.T) {
	seen := make(chan string, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/stats/history" {
			seen <- r.URL.Query().Get("days")
			w.Write([]byte(`{"from":"2026-11-06","to":"2026-12-05","days":[{"date":"2026-12-05","requests":5}]}`))
			return
		}
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	a, q := sessionsApp(t, srv)
	a.page = "overview"
	a.reload()
	await(t, a, q)
	if got := <-seen; got != "7" {
		t.Fatalf("initial stats range = %q days", got)
	}
	tt := ui.NewTester(a.View, 1100, 900)
	tt.Frame()
	// 开关是趋势卡标题行里的分段选择，不再是页面上方单独的一行。
	for _, text := range []string{"用量趋势", "近 7 天", "近 30 天"} {
		if !tt.HasText(text) {
			t.Fatalf("missing %q in the trend card header", text)
		}
	}
	click(t, tt, "近 30 天")
	await(t, a, q)
	if a.statsDays != 30 {
		t.Fatalf("statsDays = %d after choosing 30 days", a.statsDays)
	}
	if got := <-seen; got != "30" {
		t.Fatalf("stats range after the click = %q days", got)
	}
}

// sessionsServer 按 offset 分页给出会话；mode 控制 offset 之后的页怎么回应。
func sessionsServer(t *testing.T, mode string, offsets *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/sessions" {
			w.Write([]byte(`{"status":"ok"}`))
			return
		}
		*offsets = append(*offsets, r.URL.Query().Get("offset"))
		offset := 0
		fmt.Sscanf(r.URL.Query().Get("offset"), "%d", &offset)
		const pageSize = 2
		switch {
		case mode == "ignore-offset":
			offset = 0
		case mode == "fail-later" && offset > 0:
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":"boom"}`))
			return
		}
		total := 7
		sessions := []string{}
		for i := offset; i < offset+pageSize && i < total; i++ {
			sessions = append(sessions, fmt.Sprintf(`{"key":"session:s%d","requests":%d}`, i, i))
		}
		fmt.Fprintf(w, `{"enabled":true,"total":%d,"sessions":[%s]}`, total, strings.Join(sessions, ","))
	}))
}

func sessionsApp(t *testing.T, srv *httptest.Server) (*App, chan func()) {
	t.Helper()
	store, err := connection.New(filepath.Join(t.TempDir(), "connections.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Save(context.Background(), connection.Input{Name: "mock", URL: srv.URL, Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	a := New(store)
	queue := make(chan func(), 100)
	a.SetDispatcher(func(fn func()) { queue <- fn })
	t.Cleanup(a.Close)
	return a, queue
}

// 会话页一次读完全部页：搜索只认已读取的行，停在第一页时更早的会话搜不到。
func TestSessionsLoadEveryPage(t *testing.T) {
	var offsets []string
	srv := sessionsServer(t, "paged", &offsets)
	defer srv.Close()
	a, q := sessionsApp(t, srv)
	a.page = "sessions"
	a.reload()
	await(t, a, q)
	if len(a.sessions.Sessions) != 7 || a.sessions.Sessions[6].Key != "session:s6" {
		t.Fatalf("sessions = %d rows, last key %q", len(a.sessions.Sessions), lastKey(a.sessions))
	}
	if strings.Join(offsets, ",") != ",2,4,6" {
		t.Fatalf("unexpected paging sequence: %v", offsets)
	}
	if note := a.sessionCountNote(); note != "" {
		t.Fatalf("count note shown although every session is loaded: %q", note)
	}
}

// 网关不认 offset 时不会把同一页重复塞进列表；页面说明还有多少没读到。
func TestSessionsStopWhenGatewayIgnoresOffset(t *testing.T) {
	var offsets []string
	srv := sessionsServer(t, "ignore-offset", &offsets)
	defer srv.Close()
	a, q := sessionsApp(t, srv)
	a.page = "sessions"
	a.reload()
	await(t, a, q)
	if len(a.sessions.Sessions) != 2 {
		t.Fatalf("sessions = %d rows, want the 2 distinct ones", len(a.sessions.Sessions))
	}
	if note := a.sessionCountNote(); note != "共 7 个会话，已读取 2 个，其余没有读到；点「刷新」重试。" {
		t.Fatalf("count note = %q", note)
	}
	tt := ui.NewTester(a.View, 1100, 800)
	tt.Frame()
	if !tt.HasText("共 7 个会话，已读取 2 个") {
		t.Fatal("partial load is not explained on the page")
	}
}

// 某一页读失败时保留已经读到的行，不把整页变成错误。
func TestSessionsKeepLoadedRowsWhenALaterPageFails(t *testing.T) {
	var offsets []string
	srv := sessionsServer(t, "fail-later", &offsets)
	defer srv.Close()
	a, q := sessionsApp(t, srv)
	a.page = "sessions"
	a.reload()
	await(t, a, q)
	if !a.loaded || len(a.sessions.Sessions) != 2 || a.problem != "" {
		t.Fatalf("loaded=%v rows=%d problem=%q", a.loaded, len(a.sessions.Sessions), a.problem)
	}
}

func lastKey(s Sessions) string {
	if len(s.Sessions) == 0 {
		return ""
	}
	return s.Sessions[len(s.Sessions)-1].Key
}

// 「类型」列只在会话与对话同时出现时才有。
func TestSessionTableHidesTypeColumnWhenUniform(t *testing.T) {
	a, _, _ := fixture(t)
	a.page = "sessions"
	a.loaded = true
	a.sessions = Sessions{Enabled: true, Total: 2, Sessions: []Session{
		{Key: "session:a", Kind: "session"}, {Key: "session:b", Kind: "session"},
	}}
	tt := ui.NewTester(a.View, 1100, 800)
	tt.Frame()
	if tt.HasText("类型") || !tt.HasText("会话") || !tt.HasText("最近活动") {
		t.Fatal("type column should be hidden when every session has the same kind")
	}
	a.sessions.Sessions[1] = Session{Key: "conversation:b", Kind: "conversation"}
	tt.Frame()
	if !tt.HasText("类型") || !tt.HasText("对话") {
		t.Fatal("type column missing when kinds are mixed")
	}
}

// 网关给的时间是带时区的 ISO：按本机时区显示，认不出的格式原样返回。
func TestGatewayTimeDisplay(t *testing.T) {
	raw := "2026-12-05T22:16:23.98161-08:00"
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := logTime(raw); got != parsed.Local().Format("01-02 15:04:05") {
		t.Fatalf("logTime = %q", got)
	}
	utc := "2026-11-29T08:52:52Z"
	if got := shortTime(utc); got != time.Date(2026, 11, 29, 8, 52, 52, 0, time.UTC).Local().Format("01-02 15:04") {
		t.Fatalf("shortTime = %q", got)
	}
	if got := shortTime("2026-11-29 08:52:52"); got != time.Date(2026, 11, 29, 8, 52, 52, 0, time.UTC).Local().Format("01-02 15:04") {
		t.Fatalf("shortTime(space layout) = %q", got)
	}
	if shortTime("yesterday") != "yesterday" || logTime("") != "" {
		t.Fatal("unrecognized time text must be returned as is")
	}
}

func TestLatencyOrDash(t *testing.T) {
	for _, tc := range []struct {
		ms   float64
		want string
	}{{0, "—"}, {-1, "—"}, {12.4, "12 ms"}, {1540, "1.5 s"}} {
		if got := latencyOrDash(tc.ms); got != tc.want {
			t.Fatalf("latencyOrDash(%v) = %q, want %q", tc.ms, got, tc.want)
		}
	}
}

func TestModelHealthNote(t *testing.T) {
	if got := modelHealthNote(Model{Health: ModelHealth{Reason: " locally configured; upstream not verified "}}); got != "locally configured; upstream not verified" {
		t.Fatalf("reason only = %q", got)
	}
	got := modelHealthNote(Model{Health: ModelHealth{Reason: "probe failed", LastProbeAt: "2026-12-05T22:16:23-08:00", ProbeExpiresAt: "2026-12-05T23:16:23-08:00"}})
	probed, expires := shortTime("2026-12-05T22:16:23-08:00"), shortTime("2026-12-05T23:16:23-08:00")
	if got != "probe failed · 探活 "+probed+"，有效至 "+expires {
		t.Fatalf("probed = %q", got)
	}
	if got := modelHealthNote(Model{}); got != "" {
		t.Fatalf("empty health = %q", got)
	}
}

// 记忆状态筛选：下拉显示中文标签，发给网关的仍是状态值。
func TestMemoryStatusLabelsRoundTrip(t *testing.T) {
	for _, opt := range memoryStatusOptions {
		if memoryStatusValue(memoryStatusLabel(opt.Value)) != opt.Value {
			t.Fatalf("label/value round trip broke for %q", opt.Value)
		}
	}
	if memoryStatusLabel("mystery") != "mystery" || memoryStatusValue("未知") != "未知" {
		t.Fatal("unknown values must pass through unchanged")
	}
	a, _, _ := fixture(t)
	a.page = "memory"
	a.loaded = true
	a.memories = []Memory{{ID: 1, Status: "active", Statement: "记住这一点", Updated: "2026-09-26T15:55:22.849659Z"}}
	tt := ui.NewTester(a.View, 1100, 800)
	tt.Frame()
	if !tt.HasText("全部") || tt.HasText(`"all"`) {
		t.Fatal("status filter should show the Chinese label for all")
	}
	if tt.HasText("2026-09-26T15:55:22.849659Z") || !tt.HasText("更新于 "+shortTime("2026-09-26T15:55:22.849659Z")) {
		t.Fatal("memory timestamp should be shown in local time")
	}
}

// 设置页的更新日志默认收起：首屏只留一句摘要，点开才看到原文。
func TestUpdateLogIsCollapsedByDefault(t *testing.T) {
	a, _, _ := fixture(t)
	a.page = "settings"
	a.loaded = true
	a.updateStatus = GatewayUpdateStatus{Version: "dev", ApplyLog: &GatewayUpdateApplyLog{
		UpdatedAt: "2026-11-29T08:52:52Z", Tail: "line one\nline two",
	}}
	tt := ui.NewTester(a.View, 1100, 900)
	tt.Frame()
	label := "上次更新 " + shortTime("2026-11-29T08:52:52Z") + " · 查看日志"
	if !tt.HasText(label) || tt.HasText("line two") {
		t.Fatalf("update log should be collapsed behind %q", label)
	}
	click(t, tt, label)
	tt.Frame()
	if !tt.HasText("line two") {
		t.Fatal("update log did not expand")
	}
}

// 模型页的批量操作：前提与后果放进提示气泡，悬停可见；列表行收紧到两行。
func TestModelsToolbarExplainsOnHover(t *testing.T) {
	a, _, _ := fixture(t)
	a.page = "models"
	a.loaded = true
	a.models = []Model{{Name: "coding", Provider: "router", Capabilities: []string{"text"}, Enabled: boolPtr(true)}}
	tt := ui.NewTester(a.View, 900, 640)
	tt.Frame()
	if tt.HasText("批量探活只调用匿名模型") {
		t.Fatal("batch action explanation should not stay on the page")
	}
	rect, ok := tt.Find("探活匿名模型")
	if !ok {
		t.Fatal("probe button missing")
	}
	tt.Move(rect.X+rect.W/2, rect.Y+rect.H/2)
	tt.Advance(700 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("批量探活只调用匿名模型") {
		t.Fatal("probe button tooltip did not show on hover")
	}
}

func boolPtr(v bool) *bool { return &v }

// 换页从顶部开始。概览和设置的滚动区在界面树的同一位置：不各自跟踪滚动状态时
// 它们共用位置，设置页会带着概览的滚动位置出现。
func TestPageScrollResetsWhenNavigating(t *testing.T) {
	a, q, _ := fixture(t)
	// 把概览页撑到足以滚动：趋势、成本、额度各一张卡，再加一张 30 行的上游表。
	seed := func() {
		a.statsHistory = StatsHistory{From: "2026-11-29", To: "2026-12-05", Days: make([]HistoryDay, 7)}
		a.usage = Usage{From: "2026-12-05", To: "2026-12-05", Rows: make([]UsageRow, 5)}
		a.planQuotas = PlanQuotas{Quotas: []PlanQuotaEntry{{Provider: "glm"}}}
		a.dashboard = Dashboard{Providers: make([]Provider, 30)}
	}
	tt := ui.NewTester(a.View, 1180, 860)
	settingsTop := func() float32 {
		a.navigate("settings")
		await(t, a, q)
		tt.Frame()
		rect, ok := tt.Find("可还原脱敏")
		if !ok {
			t.Fatal("first settings card missing")
		}
		a.navigate("overview")
		await(t, a, q)
		seed()
		tt.Frame()
		return rect.Y
	}
	a.page = "overview"
	a.reload()
	await(t, a, q)
	seed()
	natural := settingsTop()
	for i := 0; i < 4; i++ {
		tt.Scroll(1000, 500, 0, 420)
		tt.Frame()
	}
	if rect, ok := tt.Find("上游健康"); !ok || rect.Y >= 800 {
		t.Fatalf("overview did not scroll: found=%v y=%.0f", ok, rect.Y)
	}
	a.navigate("settings")
	await(t, a, q)
	tt.Frame()
	rect, ok := tt.Find("可还原脱敏")
	if !ok || rect.Y != natural {
		t.Fatalf("settings opened scrolled: found=%v y=%.0f, want %.0f", ok, rect.Y, natural)
	}
}

// 换一条日志时明细从顶部开始，不接着上一条的滚动位置。
func TestLogDetailStartsAtTopForAnotherRow(t *testing.T) {
	a, _, _ := fixture(t)
	a.page = "logs"
	a.loaded = true
	attempts := make([]Attempt, 40)
	for i := range attempts {
		attempts[i] = Attempt{Provider: fmt.Sprintf("provider-%d", i), Status: "ok", Code: 200}
	}
	a.logs = []Log{
		{RequestID: "req-0", Timestamp: "2026-12-05T10:00:00Z", Model: "a", Attempts: attempts},
		{RequestID: "req-1", Timestamp: "2026-12-05T10:01:00Z", Model: "b", Attempts: attempts},
	}
	tt := ui.NewTester(a.View, 1180, 860)
	a.logSelected = 0
	tt.Frame()
	top, ok := tt.Find("复制 ID")
	if !ok {
		t.Fatal("detail header missing")
	}
	tt.Scroll(1000, top.Y+120, 0, 400)
	tt.Frame()
	scrolled, _ := tt.Find("复制 ID")
	if scrolled.Y >= top.Y {
		t.Fatalf("detail did not scroll: y=%.0f -> %.0f", top.Y, scrolled.Y)
	}
	a.logSelected = 1
	tt.Frame()
	if !tt.HasText("req-1") {
		t.Fatal("second log not selected")
	}
	again, _ := tt.Find("复制 ID")
	if again.Y != top.Y {
		t.Fatalf("detail for another row kept the scroll position: y=%.0f, want %.0f", again.Y, top.Y)
	}
}
