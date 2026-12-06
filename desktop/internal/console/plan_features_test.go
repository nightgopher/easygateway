package console

import (
	"context"
	"encoding/json"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/nightgopher/easygateway/desktop/internal/connection"
)

// snapshot 把当前画面存成 PNG；只在设置了 GATEWAY_QA_SCREENSHOTS 时生效。
func snapshot(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	dir := os.Getenv("GATEWAY_QA_SCREENSHOTS")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, name+".png"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, tt.Image()); err != nil {
		t.Fatal(err)
	}
}

func nextRequest(t *testing.T, requests chan string) string {
	t.Helper()
	select {
	case got := <-requests:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("request not sent")
		return ""
	}
}

func routeFixture(t *testing.T, routes string) []Route {
	t.Helper()
	var r struct {
		Routes []Route `json:"routes"`
	}
	if err := json.Unmarshal([]byte(routes), &r); err != nil {
		t.Fatal(err)
	}
	return r.Routes
}

func TestCurrentChainsKeepsOnlyFallbackRoutes(t *testing.T) {
	routes := routeFixture(t, `{"routes":[
		{"model":"coding","providers":[{"name":"glm"},{"name":"gpt"}]},
		{"model":"solo","providers":[{"name":"glm"}]}]}`)
	models := []Model{
		{Name: "coding", Providers: []string{"stale"}},
		{Name: "implicit", Providers: []string{"a", "b"}},
		{Name: "single", Providers: []string{"a"}},
	}
	chains := currentChains(routes, models)
	// 路由条目优先于模型自带的 Provider 列表；单 Provider 的模型不进方案。
	if len(chains) != 2 || strings.Join(chains["coding"], ",") != "glm,gpt" || strings.Join(chains["implicit"], ",") != "a,b" {
		t.Fatalf("chains = %v", chains)
	}
}

func TestChainSummaryIsStable(t *testing.T) {
	got := chainSummary(map[string][]string{"image": {"a", "b"}, "coding": {"glm", "gpt"}})
	if got != "coding：glm → gpt；image：a → b" {
		t.Fatal(got)
	}
	if got := chainSummary(nil); got != "" {
		t.Fatal(got)
	}
}

func TestProfileNameValidation(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"  日常  ", "日常"},
		{"", "请先填写方案名称。"},
		{"a/b", "方案名称不能包含斜杠。"},
		{`a\b`, "方案名称不能包含斜杠。"},
		{strings.Repeat("长", 41), "方案名称不能超过 40 个字。"},
	}
	for _, c := range cases {
		if name, problem := profileName(c.raw); name != c.want && problem != c.want {
			t.Fatalf("profileName(%q) = %q, %q; want %q", c.raw, name, problem, c.want)
		}
	}
	if name, problem := profileName(strings.Repeat("长", 40)); name == "" || problem != "" {
		t.Fatalf("40 字的名字应被接受: %q %q", name, problem)
	}
}

func TestQuotaNotes(t *testing.T) {
	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	used, reset := 37.54, now.Add(90*time.Minute)
	if got := quotaResetNote(PlanQuotaWindow{Percentage: &used, ResetsAt: &reset}, now); got != "约 2 小时后重置" {
		t.Fatal(got)
	}
	if got := quotaResetNote(PlanQuotaWindow{Percentage: &used}, now); got != "重置时间未知" {
		t.Fatal(got)
	}
	last, next := now.Add(-3*time.Minute), now.Add(7*time.Minute)
	status := PlanQuotaStatus{IntervalSeconds: 600, LastRefreshAt: &last, NextRefreshAt: &next}
	if got := quotaFreshness(status, now); got != "每 10 分钟自动读取，上次 3 分钟前，下次 7 分钟后。" {
		t.Fatal(got)
	}
	if got := quotaFreshness(PlanQuotaStatus{}, now); got != "自动读取已关闭，需要时点「立即读取」。" {
		t.Fatal(got)
	}
	if got := quotaFreshness(PlanQuotaStatus{IntervalSeconds: 30}, now); got != "每 30 秒自动读取。" {
		t.Fatal(got)
	}
}

func TestRelativeAndUntilText(t *testing.T) {
	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	past := []struct {
		offset time.Duration
		want   string
	}{
		{-30 * time.Second, "刚刚"},
		{-5 * time.Minute, "5 分钟前"},
		{-3 * time.Hour, "3 小时前"},
		{-2 * 24 * time.Hour, "2 天前"},
		{-10 * 24 * time.Hour, now.Add(-10 * 24 * time.Hour).Local().Format("1月2日 15:04")},
	}
	for _, c := range past {
		if got := relativeTime(now.Add(c.offset), now); got != c.want {
			t.Fatalf("relativeTime(%s) = %q, want %q", c.offset, got, c.want)
		}
	}
	future := []struct {
		offset time.Duration
		want   string
	}{
		{-time.Minute, "即将"},
		{30 * time.Second, "1 分钟后"},
		{90 * time.Second, "2 分钟后"},
		{90 * time.Minute, "约 2 小时后"},
		{30 * time.Hour, now.Add(30 * time.Hour).Local().Format("1月2日 15:04")},
	}
	for _, c := range future {
		if got := untilText(now.Add(c.offset), now); got != c.want {
			t.Fatalf("untilText(%s) = %q, want %q", c.offset, got, c.want)
		}
	}
}

func TestSessionHelpers(t *testing.T) {
	cases := map[string]string{
		"session:2026-12-04T10-31-56_4f1a2b3c4d5e": "2026-12-04T10-31-56_4f1a…",
		"conversation:c1":                          "c1",
		"bare":                                     "bare",
	}
	for key, want := range cases {
		if got := sessionTitle(key); got != want {
			t.Fatalf("sessionTitle(%q) = %q, want %q", key, got, want)
		}
	}
	if sessionKindLabel("conversation") != "对话" || sessionKindLabel("session") != "会话" {
		t.Fatal("kind labels changed")
	}
	now := time.Now()
	older := Session{Requests: 1, InputTokens: 1, LastSeen: now}
	newer := Session{Requests: 2, OutputTokens: 5, LastSeen: now.Add(time.Hour)}
	for _, column := range []string{"请求", "Tokens", "最近活动"} {
		if !sessionLess(older, newer, column) || sessionLess(newer, older, column) {
			t.Fatalf("sort by %q is wrong", column)
		}
	}
	if sessionLess(older, newer, "模型") {
		t.Fatal("unsupported column must not sort")
	}
}

// 方案入口用真实控件走一遍：切换发 apply，保存带上当前的多档回退顺序，删除要确认。
func TestRoutingProfileBarSwitchSaveDelete(t *testing.T) {
	a, q, requests := fixture(t)
	a.page = "models"
	a.reload()
	await(t, a, q)
	a.routingProfiles = []RoutingProfile{
		{Name: "日常", Chains: map[string][]string{"coding": {"glm", "gpt"}}, Active: true},
		{Name: "省钱", Chains: map[string][]string{"coding": {"kimi", "glm"}}},
	}
	tt := ui.NewTester(a.View, 1100, 1400)
	tt.Frame()
	for _, text := range []string{"coding：glm → gpt", "coding：kimi → glm", "当前回退顺序：coding：alpha → beta", "生效中"} {
		if !tt.HasText(text) {
			t.Fatalf("missing %q", text)
		}
	}
	// 方案的说明不再常驻页面：悬停在当前回退顺序上才出现。
	if tt.HasText("方案是一组回退顺序的快照") {
		t.Fatal("profile explanation should only show on hover")
	}
	rect, ok := tt.Find("当前回退顺序：coding：alpha → beta")
	if !ok {
		t.Fatal("current chain summary not found")
	}
	tt.Move(rect.X+rect.W/2, rect.Y+rect.H/2)
	tt.Advance(700 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("方案是一组回退顺序的快照") {
		t.Fatal("profile explanation tooltip did not show on hover")
	}
	tt.Move(1, 1)
	snapshot(t, tt, "routing-profiles")

	click(t, tt, "切换到方案 省钱")
	await(t, a, q)
	if got := nextRequest(t, requests); got != "POST /admin/profiles/省钱/apply null" {
		t.Fatalf("unexpected request: %s", got)
	}

	a.profileDraft = "  "
	tt.Frame()
	click(t, tt, "存为方案")
	if a.problem != "请先填写方案名称。" {
		t.Fatalf("empty name accepted: %q", a.problem)
	}
	a.problem = ""
	a.profileDraft = " 日常备用 "
	tt.Frame()
	click(t, tt, "存为方案")
	await(t, a, q)
	if got := nextRequest(t, requests); got != `PUT /admin/profiles/日常备用 {"chains":{"coding":["alpha","beta"]}}` {
		t.Fatalf("unexpected request: %s", got)
	}
	if a.profileDraft != "" || a.notice != "方案已保存" {
		t.Fatalf("save result not applied: %q %q", a.profileDraft, a.notice)
	}

	a.routingProfiles = []RoutingProfile{{Name: "省钱", Chains: map[string][]string{"coding": {"kimi", "glm"}}}}
	tt.Frame()
	click(t, tt, "删除方案 省钱")
	tt.Frame()
	if !tt.HasText("删除方案「省钱」？") {
		t.Fatal("delete confirmation dialog missing")
	}
	select {
	case got := <-requests:
		t.Fatal("delete sent before confirmation:", got)
	default:
	}
	click(t, tt, "删除")
	await(t, a, q)
	if got := nextRequest(t, requests); got != "DELETE /admin/profiles/省钱 null" {
		t.Fatalf("unexpected request: %s", got)
	}
}

// 没有方案也没有多档路由时整块不出现，模型页保持原样。
func TestRoutingProfileBarHiddenWithoutChains(t *testing.T) {
	a, _, _ := fixture(t)
	a.page = "models"
	a.loaded = true
	a.models = []Model{{Name: "solo", Provider: "glm", Capabilities: []string{"text"}}}
	tt := ui.NewTester(a.View, 1100, 900)
	tt.Frame()
	if tt.HasText("存为方案") || tt.HasText("当前回退顺序") {
		t.Fatal("profile bar shown without anything to switch")
	}
}

func TestPlanQuotaCardOnOverview(t *testing.T) {
	a, q, requests := fixture(t)
	a.page = "overview"
	a.reload()
	await(t, a, q)
	tt := ui.NewTester(a.View, 1100, 1400)
	tt.Frame()
	if tt.HasText("套餐额度") {
		t.Fatal("quota card shown without quota sources")
	}
	used := 37.54
	last := time.Now().UTC()
	a.planQuotas = PlanQuotas{
		Quotas: []PlanQuotaEntry{
			{Provider: "glm", Plan: "pro", FetchedAt: last, Windows: []PlanQuotaWindow{
				{Name: "5h", Label: "5 小时窗口", Percentage: &used, ResetsAt: &last},
				{Name: "1w", Label: "本周", Percentage: nil},
			}},
			{Provider: "kimi"},
			{Provider: "gpt", FetchedAt: last, Error: "HTTP 401"},
		},
		Status: PlanQuotaStatus{IntervalSeconds: 600, LastRefreshAt: &last},
	}
	tt.Frame()
	for _, text := range []string{"套餐额度", "已用 37.5%", "上游未给出占比", "尚未读取", "读取失败：HTTP 401", "每 10 分钟自动读取"} {
		if !tt.HasText(text) {
			t.Fatalf("missing %q", text)
		}
	}
	snapshot(t, tt, "plan-quota")
	click(t, tt, "立即读取套餐额度")
	await(t, a, q)
	if got := nextRequest(t, requests); got != "POST /admin/quotas/refresh null" {
		t.Fatalf("unexpected request: %s", got)
	}
	// 刷新后网关不再返回额度条目：卡片随之消失，而不是留在页面上。
	tt.Frame()
	if tt.HasText("套餐额度") {
		t.Fatal("stale quota card survived refresh")
	}
}

func TestSessionsPageDetailBackfillAndEmptyStates(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	calls := make(chan string, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		if r.Method != "GET" {
			calls <- r.Method + " " + r.URL.Path + " " + string(body)
		}
		switch r.URL.Path {
		case "/admin/sessions":
			json.NewEncoder(w).Encode(Sessions{Enabled: true, Total: 2,
				SessionHeaders: []string{"X-Session-ID", "X-Conversation-ID", "x-session-affinity"},
				Sessions: []Session{
					{Key: "session:sess-alpha", Kind: "session", FirstSeen: now.Add(-time.Hour), LastSeen: now,
						Requests: 2, InputTokens: 300, OutputTokens: 50, Models: []string{"glm-5.3"}, Providers: []string{"glm"}},
					{Key: "conversation:conv-beta", Kind: "conversation", LastSeen: now.Add(-time.Minute), Requests: 1,
						InputTokens: 10, OutputTokens: 0, Models: []string{"gpt-6.1-sol"}, Providers: []string{"chatgpt"},
						ErrorRequests: 1, LastStatus: "error"},
				}})
		case "/admin/sessions/backfill":
			var request struct {
				AfterID int64 `json:"after_id"`
			}
			json.Unmarshal(body, &request)
			if request.AfterID == 0 {
				w.Write([]byte(`{"scanned":2,"indexed":2,"next_id":7,"done":false}`))
			} else {
				w.Write([]byte(`{"scanned":0,"indexed":0,"next_id":7,"done":true}`))
			}
		case "/admin/sessions/session:sess-alpha":
			w.Write([]byte(`{"key":"session:sess-alpha","total":1,"requests":[{"timestamp":"` + now.Format(time.RFC3339Nano) +
				`","model":"glm-5.3","provider":"glm","status":"completed","status_code":200,"input_tokens":300,"output_tokens":50}]}`))
		default:
			w.Write([]byte(`{"status":"ok"}`))
		}
	}))
	t.Cleanup(srv.Close)
	store, err := connection.New(filepath.Join(t.TempDir(), "connections.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Save(context.Background(), connection.Input{Name: "会话网关", URL: srv.URL, Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	a := New(store)
	q := make(chan func(), 100)
	a.SetDispatcher(func(fn func()) { q <- fn })
	t.Cleanup(a.Close)
	a.page = "sessions"
	a.reload()
	await(t, a, q)
	tt := ui.NewTester(a.View, 1100, 1000)
	tt.Frame()
	for _, text := range []string{"sess-alpha", "glm-5.3", "按 X-Session-ID", "conv-beta", "按客户端会话查看"} {
		if !tt.HasText(text) {
			t.Fatalf("missing %q", text)
		}
	}

	// 选中一行后按需读取明细。
	click(t, tt, "sess-alpha")
	await(t, a, q)
	if a.sessionDetail.Key != "session:sess-alpha" || len(a.sessionDetail.Requests) != 1 {
		t.Fatalf("detail not loaded: %+v", a.sessionDetail)
	}
	tt.Frame()
	if !tt.HasText("请求明细") || !tt.HasText("HTTP 200") || !tt.HasText("入 300 / 出 50") {
		t.Fatal("detail panel missing request rows")
	}
	snapshot(t, tt, "sessions-detail")

	// 搜索只留匹配的会话，选中随之清空。
	click(t, tt, "搜索会话")
	tt.Type("beta")
	tt.Frame()
	if a.sessionSelected != -1 || !tt.HasText("conv-beta") || tt.HasText("sess-alpha") {
		t.Fatalf("search did not filter: selected=%d", a.sessionSelected)
	}

	// 回填按游标连续推进：第一批停在第 7 条，第二批从那里扫到结束。
	click(t, tt, "回填历史归档到会话索引")
	await(t, a, q)
	first, second := nextRequest(t, calls), nextRequest(t, calls)
	if first != `POST /admin/sessions/backfill {"after_id":0,"limit":1000}` || second != `POST /admin/sessions/backfill {"after_id":7,"limit":1000}` {
		t.Fatalf("backfill did not follow the cursor: %s | %s", first, second)
	}
	if b := a.sessionBackfill; !b.Done || b.Scanned != 2 || b.Indexed != 2 || b.NextID != 7 {
		t.Fatalf("backfill progress = %+v", b)
	}
	if note := a.backfillNote(now); !strings.Contains(note, "扫描 2 条归档") || strings.Contains(note, "还没扫完") {
		t.Fatalf("backfill note = %q", note)
	}
	// 游标保留：再次回填从停下的地方继续，不会从头扫。（上一轮结束后出现了完成
	// 提示条，布局下移了一行，先重绘再点，否则点在旧坐标上。）
	tt.Frame()
	click(t, tt, "回填历史归档到会话索引")
	await(t, a, q)
	if got := nextRequest(t, calls); got != `POST /admin/sessions/backfill {"after_id":7,"limit":1000}` {
		t.Fatalf("backfill restarted from the beginning: %s", got)
	}

	// 空态与未启用各自有明确说明。
	a.sessionFilter = ""
	a.sessions = Sessions{Enabled: true}
	a.loaded = true
	tt.Frame()
	if !tt.HasText("还没有带会话标识的请求") {
		t.Fatal("empty state missing")
	}
	snapshot(t, tt, "sessions-empty")
	a.sessions = Sessions{}
	tt.Frame()
	if !tt.HasText("会话索引不可用") {
		t.Fatal("disabled state missing")
	}
}

// 详情读取失败不能每帧重试一次：失败的 key 也要记下来，错误显示在面板里。
func TestSessionDetailFailureDoesNotRetryEveryFrame(t *testing.T) {
	var health atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin/sessions/") {
			health.Add(1)
			w.WriteHeader(404)
			w.Write([]byte(`{"error":"session not found"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"enabled":true,"total":1,"sessions":[{"key":"session:gone","kind":"session","requests":1,"models":["glm-5.3"],"providers":["glm"]}],"session_headers":["X-Session-ID"]}`))
	}))
	t.Cleanup(srv.Close)
	store, err := connection.New(filepath.Join(t.TempDir(), "connections.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Save(context.Background(), connection.Input{Name: "会话网关", URL: srv.URL, Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	a := New(store)
	q := make(chan func(), 100)
	a.SetDispatcher(func(fn func()) { q <- fn })
	t.Cleanup(a.Close)
	a.page = "sessions"
	a.reload()
	await(t, a, q)
	// 已经有明细的 key 不再请求。
	a.sessionDetail = SessionDetail{Key: "session:gone"}
	a.loadSessionDetail("session:gone")
	a.sessionDetail = SessionDetail{}
	a.loadSessionDetail("session:gone")
	for a.busy != "" {
		(<-q)()
	}
	if a.problem != "" || a.sessionDetail.Key != "session:gone" || a.sessionDetail.Error == "" || health.Load() != 1 {
		t.Fatalf("failure not recorded: problem=%q detail=%+v calls=%d", a.problem, a.sessionDetail, health.Load())
	}
	for i := 0; i < 3; i++ {
		a.loadSessionDetail("session:gone")
	}
	if health.Load() != 1 {
		t.Fatalf("failed detail retried every frame: calls=%d", health.Load())
	}
}

func TestPlanFeatureStateResetsOnHostChange(t *testing.T) {
	a, _, _ := fixture(t)
	a.routingProfiles = []RoutingProfile{{Name: "x"}}
	a.planQuotas = PlanQuotas{Quotas: []PlanQuotaEntry{{Provider: "glm"}}}
	a.sessions = Sessions{Enabled: true, Sessions: []Session{{Key: "session:s"}}}
	a.sessionBackfill = SessionBackfill{NextID: 9, Done: true, At: time.Now()}
	a.resetHost()
	if len(a.routingProfiles) != 0 || len(a.planQuotas.Quotas) != 0 || a.sessions.Enabled || a.sessionBackfill.NextID != 0 {
		t.Fatal("feature state leaked across hosts")
	}
}
