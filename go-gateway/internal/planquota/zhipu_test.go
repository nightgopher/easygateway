package planquota

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func floatPtr(v float64) *float64 { return &v }

func sampleBody(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/zhipu_limits_sample.json")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// utcTime 解析用例里的 RFC3339 期望值；写错的字面量会让用例直接失败。
func utcTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("bad time %q: %v", s, err)
	}
	return ts.UTC()
}

func describeFloat(v *float64) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprintf("%v", *v)
}

func describeWindow(w Window) string {
	return fmt.Sprintf("{Type:%q Unit:%d Number:%d Name:%q Label:%q Percentage:%s Total:%s ResetsAt:%s}",
		w.Type, w.Unit, w.Number, w.Name, w.Label, describeFloat(w.Percentage), describeFloat(w.Total),
		w.ResetsAt.Format(time.RFC3339Nano))
}

// assertWindows 逐字段比较窗口；时间按时刻比较，并要求实现给出的是 UTC。
func assertWindows(t *testing.T, got, want []Window) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d windows, want %d\n got: %s\nwant: %s", len(got), len(want), describeWindows(got), describeWindows(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Type != w.Type || g.Unit != w.Unit || g.Number != w.Number || g.Name != w.Name || g.Label != w.Label ||
			describeFloat(g.Percentage) != describeFloat(w.Percentage) || describeFloat(g.Total) != describeFloat(w.Total) ||
			!g.ResetsAt.Equal(w.ResetsAt) || g.ResetsAt.Location() != time.UTC {
			t.Errorf("window %d:\n got %s\nwant %s", i, describeWindow(g), describeWindow(w))
		}
	}
}

func describeWindows(ws []Window) string {
	parts := make([]string, 0, len(ws))
	for _, w := range ws {
		parts = append(parts, describeWindow(w))
	}
	return strings.Join(parts, "\n      ")
}

func TestParseZhipuSample(t *testing.T) {
	plan, windows, err := ParseZhipu(sampleBody(t))
	if err != nil {
		t.Fatalf("ParseZhipu: %v", err)
	}
	if plan != "pro" {
		t.Errorf("plan = %q, want %q", plan, "pro")
	}
	want := []Window{
		{Type: "TOKENS_LIMIT", Unit: 3, Number: 5, Name: "5h", Label: "5 小时窗口", Percentage: floatPtr(12), ResetsAt: utcTime(t, "2025-09-25T11:33:20Z")},
		{Type: "TOKENS_LIMIT", Unit: 6, Number: 1, Name: "1w", Label: "每周窗口", Percentage: floatPtr(40), ResetsAt: utcTime(t, "2025-09-27T11:33:20Z")},
		{Type: "TIME_LIMIT", Unit: 5, Number: 1, Name: "1mo", Label: "每月窗口", Percentage: floatPtr(3), ResetsAt: utcTime(t, "2025-10-01T00:00:00Z")},
	}
	assertWindows(t, windows, want)
}

func TestParseZhipuShapes(t *testing.T) {
	// 1758800000 秒与 1758800000000 毫秒是同一时刻。
	const resetAt = "2025-09-25T11:33:20Z"
	fiveHours := func(mutate func(*Window)) Window {
		w := Window{Type: "TOKENS_LIMIT", Unit: 3, Number: 5, Name: "5h", Label: "5 小时窗口"}
		if mutate != nil {
			mutate(&w)
		}
		return w
	}
	cases := []struct {
		name     string
		body     string
		wantPlan string
		want     []Window
	}{
		{
			name:     "absent percentage is unknown",
			body:     `{"success":true,"data":{"level":"pro","limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"nextResetTime":1758800000000}]}}`,
			wantPlan: "pro",
			want:     []Window{fiveHours(func(w *Window) { w.ResetsAt = utcTime(t, resetAt) })},
		},
		{
			name: "null percentage is unknown",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":null}]}}`,
			want: []Window{fiveHours(nil)},
		},
		{
			name: "unparseable percentage is unknown",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":"soon"}]}}`,
			want: []Window{fiveHours(nil)},
		},
		{
			name: "zero percentage is a known zero",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":0}]}}`,
			want: []Window{fiveHours(func(w *Window) { w.Percentage = floatPtr(0) })},
		},
		{
			name: "numbers may arrive as strings",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":"3","number":"5","percentage":"12.5","nextResetTime":"1758800000000"}]}}`,
			want: []Window{fiveHours(func(w *Window) {
				w.Percentage = floatPtr(12.5)
				w.ResetsAt = utcTime(t, resetAt)
			})},
		},
		{
			name: "reset time in seconds",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"nextResetTime":1758800000}]}}`,
			want: []Window{fiveHours(func(w *Window) { w.ResetsAt = utcTime(t, resetAt) })},
		},
		{
			name: "reset time at the threshold is still seconds",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"nextResetTime":100000000000}]}}`,
			want: []Window{fiveHours(func(w *Window) { w.ResetsAt = time.Unix(100000000000, 0).UTC() })},
		},
		{
			name: "reset time just above the threshold is milliseconds",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"nextResetTime":100000000001}]}}`,
			want: []Window{fiveHours(func(w *Window) { w.ResetsAt = time.UnixMilli(100000000001).UTC() })},
		},
		{
			name: "zero, negative and absent reset times mean no reset",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"nextResetTime":0},{"type":"TOKENS_LIMIT","unit":6,"number":1,"nextResetTime":-5},{"type":"TIME_LIMIT","unit":5,"number":1}]}}`,
			want: []Window{
				fiveHours(nil),
				{Type: "TOKENS_LIMIT", Unit: 6, Number: 1, Name: "1w", Label: "每周窗口"},
				{Type: "TIME_LIMIT", Unit: 5, Number: 1, Name: "1mo", Label: "每月窗口"},
			},
		},
		{
			name: "unknown unit keeps the upstream values",
			body: `{"success":true,"data":{"limits":[{"type":"MYSTERY_LIMIT","unit":9,"number":4,"percentage":80}]}}`,
			want: []Window{{Type: "MYSTERY_LIMIT", Unit: 9, Number: 4, Name: "u9n4", Label: "4 × unit 9", Percentage: floatPtr(80)}},
		},
		{
			name: "weekly window written as seven days",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":6,"number":7}]}}`,
			want: []Window{{Type: "TOKENS_LIMIT", Unit: 6, Number: 7, Name: "7d", Label: "7 天窗口"}},
		},
		{
			name: "week without a number",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":6,"number":0}]}}`,
			want: []Window{{Type: "TOKENS_LIMIT", Unit: 6, Number: 0, Name: "1w", Label: "每周窗口"}},
		},
		{
			name: "five hours without a number",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":0},{"type":"TOKENS_LIMIT","unit":3,"number":-2}]}}`,
			want: []Window{
				{Type: "TOKENS_LIMIT", Unit: 3, Number: 0, Name: "5h", Label: "5 小时窗口"},
				{Type: "TOKENS_LIMIT", Unit: 3, Number: -2, Name: "5h#2", Label: "5 小时窗口"},
			},
		},
		{
			name: "duplicate names get a sequence number",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5},{"type":"TOKENS_LIMIT","unit":3,"number":5},{"type":"TOKENS_LIMIT","unit":3,"number":5}]}}`,
			want: []Window{
				fiveHours(nil),
				fiveHours(func(w *Window) { w.Name = "5h#2" }),
				fiveHours(func(w *Window) { w.Name = "5h#3" }),
			},
		},
		{
			name:     "unknown fields are ignored",
			body:     `{"success":true,"traceId":"abc","data":{"level":"max","userId":7,"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":1,"remaining":99,"foo":{"bar":[1]}}]},"extra":true}`,
			wantPlan: "max",
			want:     []Window{fiveHours(func(w *Window) { w.Percentage = floatPtr(1) })},
		},
		{
			name: "total comes from total, else units",
			body: `{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"total":100},{"type":"TOKENS_LIMIT","unit":6,"number":1,"units":"50"}]}}`,
			want: []Window{
				fiveHours(func(w *Window) { w.Total = floatPtr(100) }),
				{Type: "TOKENS_LIMIT", Unit: 6, Number: 1, Name: "1w", Label: "每周窗口", Total: floatPtr(50)},
			},
		},
		{
			name: "null limit entries are skipped",
			body: `{"success":true,"data":{"limits":[null,{"type":"TOKENS_LIMIT","unit":6,"number":1},null]}}`,
			want: []Window{{Type: "TOKENS_LIMIT", Unit: 6, Number: 1, Name: "1w", Label: "每周窗口"}},
		},
	}
	for _, tc := range cases {
		plan, windows, err := ParseZhipu([]byte(tc.body))
		if err != nil {
			t.Errorf("%s: ParseZhipu: %v", tc.name, err)
			continue
		}
		if plan != tc.wantPlan {
			t.Errorf("%s: plan = %q, want %q", tc.name, plan, tc.wantPlan)
		}
		assertWindows(t, windows, tc.want)
	}
}

// 成功但没有窗口是参考实现认定的“key 不在套餐上”的形状：不报错，交给调用方解释。
func TestParseZhipuNoWindowsIsNotAnError(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantPlan string
	}{
		{"empty limits", `{"success":true,"data":{"level":"pro","limits":[]}}`, "pro"},
		{"absent limits", `{"success":true,"data":{"level":""}}`, ""},
		{"null limits", `{"success":true,"data":{"level":"pro","limits":null}}`, "pro"},
		{"only null entries", `{"success":true,"data":{"limits":[null]}}`, ""},
	}
	for _, tc := range cases {
		plan, windows, err := ParseZhipu([]byte(tc.body))
		if err != nil {
			t.Errorf("%s: unexpected error %v", tc.name, err)
			continue
		}
		if plan != tc.wantPlan {
			t.Errorf("%s: plan = %q, want %q", tc.name, plan, tc.wantPlan)
		}
		if windows == nil || len(windows) != 0 {
			t.Errorf("%s: windows = %v, want an empty non-nil slice", tc.name, windows)
		}
	}
}

func TestParseZhipuErrors(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		wantIn []string
	}{
		{"refusal envelope", `{"code":1000,"msg":"身份验证失败。","success":false}`, []string{"1000", "身份验证失败。"}},
		{"refusal with a string code", `{"code":"1113","msg":"余额不足或无可用资源包,请充值。","success":false}`, []string{"1113", "余额不足或无可用资源包,请充值。"}},
		{"refusal without a message", `{"code":1302,"success":false}`, []string{"1302"}},
		{"success absent", `{"data":{"level":"pro","limits":[]}}`, []string{"success"}},
		{"success is not a boolean", `{"success":"true","data":{"limits":[]}}`, []string{"decode"}},
		{"data absent", `{"success":true}`, []string{"no plan data"}},
		{"data null", `{"success":true,"data":null}`, []string{"no plan data"}},
		{"data is not an object", `{"success":true,"data":[]}`, []string{"decode"}},
		{"malformed json", `{"success":true,`, []string{"decode"}},
		{"empty body", ``, []string{"decode"}},
		{"html body", `<html>login</html>`, []string{"decode"}},
		{"json array", `[]`, []string{"decode"}},
		{"trailing garbage", `{"success":true,"data":{}} oops`, []string{"decode"}},
	}
	for _, tc := range cases {
		plan, windows, err := ParseZhipu([]byte(tc.body))
		if err == nil {
			t.Errorf("%s: err = nil, plan = %q, windows = %v", tc.name, plan, windows)
			continue
		}
		if plan != "" || len(windows) != 0 {
			t.Errorf("%s: got plan %q and %d windows alongside an error", tc.name, plan, len(windows))
		}
		for _, want := range tc.wantIn {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not contain %q", tc.name, err, want)
			}
		}
	}
}

func TestUpstreamMessageIsTruncatedOnRuneBoundary(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want string
	}{
		// 200 字节装得下 66 个三字节的汉字，第 67 个不能被切成半个。
		{"ascii", strings.Repeat("x", 300), strings.Repeat("x", 200) + "…"},
		{"cjk keeps whole characters", strings.Repeat("错", 300), strings.Repeat("错", 66) + "…"},
	}
	for _, tc := range cases {
		_, _, err := ParseZhipu([]byte(`{"code":1000,"msg":"` + tc.msg + `","success":false}`))
		if err == nil {
			t.Errorf("%s: err = nil", tc.name)
			continue
		}
		if !strings.HasSuffix(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not end with the truncated message %q", tc.name, err, tc.want)
		}
	}
}
