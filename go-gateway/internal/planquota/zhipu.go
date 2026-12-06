package planquota

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// msThreshold 区分 nextResetTime 是毫秒还是秒：1e11 秒是公元 5138 年，1e11 毫秒
// 只是 1973 年。现实中的毫秒时间戳远大于它，秒时间戳远小于它。
const msThreshold = 1e11

// zhipuEnvelope 是 /api/monitor/usage/quota/limit 的响应：
//
//	{"success":true,"data":{"level":"pro","limits":[
//	  {"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":12,"nextResetTime":1758800000000},
//	  …]}}
//
// 同一个信封也会以 HTTP 200 回绝一个 key：
//
//	{"code":1000,"msg":"身份验证失败。","success":false}
type zhipuEnvelope struct {
	Success *bool          `json:"success"`
	Code    any            `json:"code"`
	Msg     any            `json:"msg"`
	Data    *zhipuPlanData `json:"data"`
}

type zhipuPlanData struct {
	Level  string        `json:"level"`
	Limits []*zhipuLimit `json:"limits"`
}

// zhipuLimit 的数字字段用 any 接收：有的部署会把 JSON 数字写成字符串，统一交给
// optionalNumber 解释。
type zhipuLimit struct {
	Type          string `json:"type"`
	Unit          any    `json:"unit"`
	Number        any    `json:"number"`
	Percentage    any    `json:"percentage"`
	NextResetTime any    `json:"nextResetTime"`
	Total         any    `json:"total"`
	Units         any    `json:"units"`
}

// ParseZhipu 解析智谱额度接口的响应正文。响应形状与结果的对应关系：
//
//   - {"success":true,"data":{"level":…,"limits":[…]}}：返回 level 和按上游顺序
//     的窗口。
//   - success 为 true，但 limits 缺失、为 null 或为空数组：返回 level 和空窗口，
//     不报错。参考实现（yetone/magpie）把这个形状当作“key 不在套餐上”（按量付费
//     的 key 没有窗口）；但它在读到零个窗口时还会按团队 key 再问一次，说明团队
//     key 也可能给出同样的形状，所以这里不下结论，由调用方决定含义。
//   - success 为 false：上游以 HTTP 200 回绝的信封，返回带上回 code/msg 的错误。
//   - success 缺失、data 缺失或为 null、正文不是 JSON 对象：返回错误。
//
// percentage 缺失或认不出时是 nil（未知），绝不当作 0。
func ParseZhipu(body []byte) (plan string, windows []Window, err error) {
	var env zhipuEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return "", nil, fmt.Errorf("planquota: decode zhipu quota response: %w", err)
	}
	switch {
	case env.Success == nil:
		return "", nil, upstreamError("response has no success flag", env)
	case !*env.Success:
		return "", nil, upstreamError("request was refused", env)
	case env.Data == nil:
		return "", nil, upstreamError("response has no plan data", env)
	}

	windows = make([]Window, 0, len(env.Data.Limits))
	seen := map[string]bool{}
	for _, l := range env.Data.Limits {
		if l == nil {
			continue
		}
		unit, _ := optionalNumber(l.Unit)
		number, _ := optionalNumber(l.Number)
		w := Window{Type: l.Type, Unit: int(unit), Number: int(number)}
		w.Name, w.Label = windowName(w.Unit, w.Number)
		if v, ok := optionalNumber(l.Percentage); ok {
			w.Percentage = &v
		}
		if v, ok := optionalNumber(l.Total); ok {
			w.Total = &v
		} else if v, ok := optionalNumber(l.Units); ok {
			w.Total = &v
		}
		if v, ok := optionalNumber(l.NextResetTime); ok {
			w.ResetsAt = resetTime(v)
		}
		// 前端拿 Name 当 key，同一响应里撞名时给后来的加序号。
		for base, seq := w.Name, 2; seen[w.Name]; seq++ {
			w.Name = base + "#" + strconv.Itoa(seq)
		}
		seen[w.Name] = true
		windows = append(windows, w)
	}
	return env.Data.Level, windows, nil
}

// windowName 由 unit/number 推出窗口的短名和展示名。语义取自参考实现
// （yetone/magpie）对智谱的说明：unit 3 是小时，团队套餐的 5 小时窗口不带
// number；unit 6 是周，上游用 number 1 和 7 两种写法都出现过；unit 5 是月，
// 其中 TIME_LIMIT 指当月 MCP 工具调用额度，用尽不影响模型调用。没见过的
// unit 原样编进名字，前端照样能拿 Name 做稳定的 key。number 缺失或非正时按
// 该单位最常见的窗口取值（小时 5、周 1、月 1）。
func windowName(unit, number int) (name, label string) {
	switch unit {
	case 3:
		if number <= 0 {
			number = 5
		}
		return fmt.Sprintf("%dh", number), fmt.Sprintf("%d 小时窗口", number)
	case 5:
		if number <= 1 {
			return "1mo", "每月窗口"
		}
		return fmt.Sprintf("%dmo", number), fmt.Sprintf("%d 个月窗口", number)
	case 6:
		if number == 1 || number <= 0 {
			return "1w", "每周窗口"
		}
		return fmt.Sprintf("%dd", number), fmt.Sprintf("%d 天窗口", number)
	default:
		return fmt.Sprintf("u%dn%d", unit, number), fmt.Sprintf("%d × unit %d", number, unit)
	}
}

// optionalNumber 把 JSON 数字或数字字符串读成 float64；缺失、null 或认不出的
// 值返回 false，由调用方按“未知”处理。
func optionalNumber(v any) (float64, bool) {
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case string:
		var err error
		if f, err = strconv.ParseFloat(strings.TrimSpace(n), 64); err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	// ParseFloat 认 "NaN"/"Inf" 这类字符串，它们不是可展示的用量。
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// resetTime 把上游的 nextResetTime 换成 UTC 时间：大于 msThreshold 的按毫秒
// 算，其余按秒算。缺失、0 或负数表示没有重置时间，返回零值。
func resetTime(v float64) time.Time {
	switch {
	case v <= 0:
		return time.Time{}
	case v > msThreshold:
		return time.UnixMilli(int64(v)).UTC()
	default:
		return time.Unix(int64(v), 0).UTC()
	}
}

// upstreamError 生成带上回 code/msg 的错误；msg 至多保留 200 字节，避免整段
// 上游正文进入日志。
func upstreamError(what string, env zhipuEnvelope) error {
	msg := "planquota: zhipu quota " + what
	if code := codeText(env.Code); code != "" {
		msg += " (code " + snippet([]byte(code)) + ")"
	}
	if text, _ := env.Msg.(string); text != "" {
		msg += ": " + snippet([]byte(text))
	}
	return errors.New(msg)
}

// codeText 读上游的 code：多数是数字，个别部署写成字符串。
func codeText(v any) string {
	switch c := v.(type) {
	case float64:
		return strconv.FormatInt(int64(c), 10)
	case string:
		return strings.TrimSpace(c)
	}
	return ""
}
