package modelcatalog

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustParse(t *testing.T, doc string) *Catalog {
	t.Helper()
	c, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return c
}

// heapInUse 在强制 GC 之后返回当前堆占用，用来估算一份解析结果常驻多少内存。
// 单次 runtime.GC 返回时并发清扫未必结束，HeapAlloc 里还混着上一阶段的垃圾，所以连做几轮。
func heapInUse() uint64 {
	for range 3 {
		runtime.GC()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// parseFixture 是手写的最小目录：2 个 provider、3 个模型，分别覆盖正常值、字符串形式
// 的数字，以及各种类型错误。
const parseFixture = `{
  "alpha": {
    "id": "alpha", "name": "Alpha", "doc": "https://example.com", "env": ["ALPHA_API_KEY"], "npm": "@alpha/ai",
    "api": "HTTPS://Api.Example.COM/v1/",
    "models": {
      "m-normal": {
        "cost": {"input": 1.5, "output": 4, "cache_read": 0.1, "cache_write": 2, "tiers": [{"input": 3, "output": 9}]},
        "limit": {"context": 200000, "output": 32768, "input": 150000},
        "modalities": {"input": ["text", "image", "", "hologram"], "output": ["text"]},
        "reasoning": true, "tool_call": false, "release_date": "2025-03-14",
        "attachment": true, "interleaved": {"a": 1}, "open_weights": true, "family": "m",
        "knowledge": "2024-06", "structured_output": "strict", "temperature": true,
        "description": "d", "canonical_model_id": "m", "last_updated": "2025-01-01"
      },
      "m-strings": {
        "cost": {"input": "2", "output": "10", "cache_read": "0.25", "cache_write": "3.5"},
        "limit": {"context": "1000000", "output": "131072"},
        "modalities": {"input": ["Text", " PDF "]},
        "reasoning": "true", "tool_call": "false", "release_date": "2025-09"
      }
    }
  },
  "beta": {
    "id": "beta", "name": "Beta", "env": ["BETA_API_KEY"], "api": null,
    "models": {
      "m-broken": {
        "cost": {"input": true, "output": "not-a-number", "cache_read": null, "cache_write": -1},
        "limit": "big",
        "modalities": {"input": "text", "output": 7},
        "reasoning": "yes", "tool_call": 1, "release_date": 20250314
      }
    }
  }
}`

var parseFixtureWant = map[string]Entry{
	"alpha/m-normal": {
		ProviderID: "alpha", ModelID: "m-normal", Released: "2025-03-14",
		Reasoning: true, ToolCall: false,
		InputModalities: []string{"text", "image"}, // 空成员和未知值 "hologram" 被丢弃
		ContextTokens:   200000, OutputTokens: 32768,
		InputPerM: 1.5, OutputPerM: 4, CacheReadPerM: 0.1, CacheWritePerM: 2,
		HasPrice: true, // tiers 被忽略，用的是顶层单价
	},
	"alpha/m-strings": {
		ProviderID: "alpha", ModelID: "m-strings", Released: "2025-09",
		Reasoning: true, ToolCall: false,
		InputModalities: []string{"text", "pdf"}, // 规范成小写
		ContextTokens:   1000000, OutputTokens: 131072,
		InputPerM: 2, OutputPerM: 10, CacheReadPerM: 0.25, CacheWritePerM: 3.5,
		HasPrice: true,
	},
	// 类型不对的字段逐个归零（= 未知），条目本身和其余字段不受影响。
	"beta/m-broken": {
		ProviderID: "beta", ModelID: "m-broken",
		InputModalities: nil,
		HasPrice:        false,
	},
}

func TestParseFixture(t *testing.T) {
	c := mustParse(t, parseFixture)
	if got, want := c.Info(), (SourceInfo{Providers: 2, Models: 3}); got != want {
		t.Errorf("Info() = %+v, want %+v", got, want)
	}
	for key, want := range parseFixtureWant {
		providerID, modelID, _ := strings.Cut(key, "/")
		got, ok := c.Lookup(providerID, modelID)
		if !ok {
			t.Errorf("Lookup(%q) not found", key)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Lookup(%q) =\n  %+v\nwant\n  %+v", key, got, want)
		}
	}
}

func TestParseRejectsInvalidDocuments(t *testing.T) {
	cases := []struct {
		name   string
		doc    string
		wantIs error // nil 表示只要求报错
	}{
		{"empty", "", errEmptyDocument},
		{"whitespace only", " \n\t\r\n", errEmptyDocument},
		{"null", "null", errNotObject},
		{"array", "[]", errNotObject},
		{"string", `"providers"`, errNotObject},
		{"number", "42", errNotObject},
		{"truncated model", `{"alpha": {"models": {"m": {"limit": {"context": 1}`, nil},
		{"truncated provider", `{"alpha": {`, nil},
		{"unterminated string", `{"alpha": {"api": "https://`, nil},
		{"bad escape", `{"alpha": {"api": "\q"}}`, nil},
		{"trailing value", `{"alpha": {}} {"beta": {}}`, errTrailingData},
		{"trailing garbage", `{"alpha": {}} garbage`, nil},
		{"trailing NUL", "{\"alpha\": {}}\x00", nil},
		{"truncated inside a skipped array", `{"alpha": [[1, {"x": [2`, nil},
		{"truncated skipped field", `{"alpha": {"env": ["X"], "api": "https://a.example/v1", "models": {"m": {`, nil},
		{"truncated after a skipped provider", `{"alpha": [1, 2], "beta": {"api": "https://b.example/v1"`, nil},
	}
	for _, tc := range cases {
		c, err := Parse([]byte(tc.doc))
		if err == nil {
			t.Errorf("%s: Parse(%q) succeeded with %+v, want error", tc.name, tc.doc, c.Info())
			continue
		}
		if c != nil {
			t.Errorf("%s: Parse returned a catalog together with an error", tc.name)
		}
		if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
			t.Errorf("%s: error = %v, want errors.Is %v", tc.name, err, tc.wantIs)
		}
	}
}

func TestParseSkipsMalformedEntries(t *testing.T) {
	c := mustParse(t, `{
	  "ok": {"api": "https://ok.example/v1", "models": {
	    "good": {"limit": {"context": 5}, "modalities": {"input": ["text"]}},
	    "not-object": "x", "array": [], "number": 7, "null": null
	  }},
	  "bad": "not an object", "array": [], "number": 3, "nullp": null,
	  "no-models": {"api": "https://none.example/v1"},
	  "bad-models": {"api": "https://badmodels.example/v1", "models": [1, 2]},
	  "null-models": {"api": "https://nullmodels.example/v1", "models": null},
	  "bad-api": {"api": {"url": "x"}, "models": {"m": {"limit": {"context": 9}}}}
	}`)

	if got, want := c.Info(), (SourceInfo{Providers: 5, Models: 2}); got != want {
		t.Fatalf("Info() = %+v, want %+v", got, want)
	}
	if e, ok := c.Lookup("ok", "good"); !ok || e.ContextTokens != 5 || !reflect.DeepEqual(e.InputModalities, []string{"text"}) {
		t.Errorf("Lookup(ok, good) = %+v, %v", e, ok)
	}
	if e, ok := c.Lookup("bad-api", "m"); !ok || e.ContextTokens != 9 {
		t.Errorf("Lookup(bad-api, m) = %+v, %v", e, ok)
	}
	for _, key := range [][2]string{{"ok", "not-object"}, {"ok", "array"}, {"bad", ""}, {"array", ""}} {
		if _, ok := c.Lookup(key[0], key[1]); ok {
			t.Errorf("Lookup(%q, %q) found a malformed entry", key[0], key[1])
		}
	}
	// api 可用但 models 损坏的 provider 仍能被推断到，只是没有模型。
	if id, ok := c.ResolveProvider("https://badmodels.example/v1/x", ""); !ok || id != "bad-models" {
		t.Errorf("ResolveProvider(bad-models) = %q, %v", id, ok)
	}
	// api 不是字符串的 provider 无法推断，但可以显式绑定。
	if _, ok := c.ResolveProvider("https://x.example/", ""); ok {
		t.Error("ResolveProvider inferred a provider from an unrelated host")
	}
	if id, ok := c.ResolveProvider("", "bad-api"); !ok || id != "bad-api" {
		t.Errorf("ResolveProvider(explicit bad-api) = %q, %v", id, ok)
	}
}

// 跳过形状不对的值之后，解码器的位置必须正好落在这个值的末尾，否则后面的 provider
// 会被错位读取。这里把各种需要跳过的形状嵌在一起，再校验其后的 provider。
func TestParseKeepsPositionAfterSkippedValues(t *testing.T) {
	c := mustParse(t, `{
	  "junk-a": [[1, {"deep": [true, null]}], "x"],
	  "junk-b": {"api": [1, 2], "doc": {"nested": [1, {"x": "y"}]}, "env": [["a"], {"b": 1}], "models": [[1], {"a": [2]}, [3]], "name": 5},
	  "junk-c": {"api": {"url": "https://x.example"}, "models": {"ok": {"limit": {"context": 7}}, "nested": [{"a": 1}], "n": null}, "extra": [{"z": [1]}]},
	  "junk-d": {"api": "https://junk-d.example/v1", "models": "not an object"},
	  "junk-e": {"api": "https://junk-e.example/v1", "models": null},
	  "after": {"id": "after", "env": ["AFTER_API_KEY"], "api": "https://after.example/v1", "npm": "x", "models": {"m": {"limit": {"context": 8}}}}
	}`)

	// junk-a 本身是数组，整个 provider 被跳过；junk-b/c/d/e 的 api 或 models 各有问题，但 provider 仍在。
	if got, want := c.Info(), (SourceInfo{Providers: 5, Models: 2}); got != want {
		t.Fatalf("Info() = %+v, want %+v", got, want)
	}
	if e, ok := c.Lookup("after", "m"); !ok || e.ContextTokens != 8 {
		t.Errorf("Lookup(after, m) = %+v, %v; want context 8", e, ok)
	}
	if e, ok := c.Lookup("junk-c", "ok"); !ok || e.ContextTokens != 7 {
		t.Errorf("Lookup(junk-c, ok) = %+v, %v; want context 7", e, ok)
	}
	for _, key := range [][2]string{{"junk-a", ""}, {"junk-b", ""}, {"after", "ok"}, {"junk-c", "nested"}, {"junk-c", "n"}} {
		if _, ok := c.Lookup(key[0], key[1]); ok {
			t.Errorf("Lookup(%q, %q) found an entry that should have been skipped", key[0], key[1])
		}
	}
	for _, tc := range []struct {
		baseURL string
		wantOK  bool
	}{
		{"https://junk-b.example/v1/x", false}, // api 是数组，无法推断
		{"https://x.example/v1/x", false},      // junk-c 的 api 是对象，无法推断
		{"https://junk-d.example/v1/x", true},  // models 不是对象，但 api 仍可用
		{"https://junk-e.example/v1/x", true},
		{"https://after.example/v1/x", true},
	} {
		if id, ok := c.ResolveProvider(tc.baseURL, ""); ok != tc.wantOK {
			t.Errorf("ResolveProvider(%q) = %q, %v; want ok = %v", tc.baseURL, id, ok, tc.wantOK)
		}
	}
}

func TestFlexNumberIsDefensive(t *testing.T) {
	cases := []struct {
		json string
		want float64
	}{
		{`{"v": 1.5}`, 1.5}, {`{"v": "1.5"}`, 1.5}, {`{"v": " 2 "}`, 2}, {`{"v": 0}`, 0}, {`{}`, 0},
		{`{"v": "NaN"}`, 0}, {`{"v": "Inf"}`, 0}, {`{"v": "-Infinity"}`, 0}, {`{"v": 1e400}`, 0},
		{`{"v": -1}`, 0}, {`{"v": null}`, 0}, {`{"v": true}`, 0}, {`{"v": {}}`, 0}, {`{"v": []}`, 0},
		{`{"v": "x"}`, 0}, {`{"v": ""}`, 0},
	}
	for _, tc := range cases {
		var got struct {
			V flexNumber `json:"v"`
		}
		if err := json.Unmarshal([]byte(tc.json), &got); err != nil {
			t.Errorf("%s: %v", tc.json, err)
			continue
		}
		if float64(got.V) != tc.want {
			t.Errorf("%s: v = %v, want %v", tc.json, got.V, tc.want)
		}
	}

	maxTokens := int(math.Min(float64(math.MaxInt), 9223372036854774784))
	tokenCases := []struct {
		n    flexNumber
		want int
	}{
		{0, 0}, {0.9, 0}, {-3, 0}, {1, 1}, {1000000.9, 1000000}, {1e6, 1000000},
		{9223372036854774784, maxTokens}, {1e19, math.MaxInt}, {1e30, math.MaxInt},
	}
	for _, tc := range tokenCases {
		if got := tc.n.tokens(); got != tc.want {
			t.Errorf("tokens(%v) = %d, want %d", tc.n, got, tc.want)
		}
	}
}

// resolveFixture 覆盖 ResolveProvider 的各种匹配规则。
const resolveFixture = `{
  "zhipuai-coding-plan": {"api": "https://open.bigmodel.cn/api/coding/paas/v4", "models": {}},
  "zhipuai": {"api": "https://open.bigmodel.cn/api/paas/v4", "models": {}},
  "mixed-case": {"api": "HTTPS://API.Example.COM:443/v1/", "models": {}},
  "http-default": {"api": "http://api.example.com/v1", "models": {}},
  "custom-port": {"api": "http://127.0.0.1:1337/v1", "models": {}},
  "bare-host": {"api": "https://bare.example.com", "models": {}},
  "siliconflow-cn": {"api": "https://api.siliconflow.cn/v1", "models": {}},
  "tie-b": {"api": "https://tie.example.com/v1", "models": {}},
  "tie-a": {"api": "https://tie.example.com/v1/", "models": {}},
  "deep": {"api": "https://deep.example.com/api/v1", "models": {}},
  "shallow": {"api": "https://deep.example.com/", "models": {}},
  "no-api": {"api": null, "models": {}},
  "relative": {"api": "${BASE_URL}/v1", "models": {}},
  "ftp": {"api": "ftp://ftp.example.com/v1", "models": {}},
  "no-host": {"api": "/v1/chat", "models": {}},
  "bad-port": {"api": "https://badport.example.com:abc/v1", "models": {}}
}`

func TestResolveProvider(t *testing.T) {
	c := mustParse(t, resolveFixture)
	cases := []struct {
		name       string
		baseURL    string
		explicitID string
		wantID     string
		wantOK     bool
	}{
		// 显式绑定只做精确匹配。
		{"explicit hit", "https://open.bigmodel.cn/api/paas/v4/chat/completions", "zhipuai", "zhipuai", true},
		{"explicit hit without base URL", "", "zhipuai", "zhipuai", true},
		{"explicit hit for provider without api", "", "no-api", "no-api", true},
		{"explicit id wins over inference", "https://open.bigmodel.cn/api/paas/v4/x", "deep", "deep", true},
		{"explicit miss does not fall back to inference", "https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", "unknown-provider", "", false},
		{"explicit miss is exact", "https://open.bigmodel.cn/api/paas/v4", "ZhipuAI", "", false},
		{"empty explicit id uses inference", "https://open.bigmodel.cn/api/paas/v4/x", "", "zhipuai", true},

		// host 相同取路径前缀最长者。
		{"longest prefix wins (coding plan)", "https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", "", "zhipuai-coding-plan", true},
		{"pay-as-you-go path", "https://open.bigmodel.cn/api/paas/v4/chat/completions", "", "zhipuai", true},
		{"exact path", "https://open.bigmodel.cn/api/paas/v4", "", "zhipuai", true},
		{"exact path with trailing slash", "https://open.bigmodel.cn/api/paas/v4/", "", "zhipuai", true},
		{"deeper beats shallower", "https://deep.example.com/api/v1/chat/completions", "", "deep", true},
		{"shallower still covers other paths", "https://deep.example.com/other/v1", "", "shallow", true},
		{"bare host covers every path", "https://bare.example.com/whatever/chat/completions", "", "bare-host", true},
		{"tie broken by smallest provider id", "https://tie.example.com/v1/chat/completions", "", "tie-a", true},
		{"path prefix is per segment", "https://api.example.com/v10/chat/completions", "", "", false},
		{"sibling path is not a prefix", "https://open.bigmodel.cn/api/coding/paas/v3/x", "", "", false},
		{"path is case-sensitive", "https://open.bigmodel.cn/API/PAAS/V4/chat/completions", "", "", false},

		// baseURL 比目录 api 短：只有同主机下唯一的候选才认。
		{"bare host resolves to the only provider on that host", "https://api.siliconflow.cn", "", "siliconflow-cn", true},
		{"bare host with trailing slash", "https://api.siliconflow.cn/", "", "siliconflow-cn", true},
		{"distinguishing prefix resolves on a shared host", "https://open.bigmodel.cn/api/coding", "", "zhipuai-coding-plan", true},
		{"bare host on a shared host stays ambiguous", "https://open.bigmodel.cn", "", "", false},
		{"common prefix on a shared host stays ambiguous", "https://open.bigmodel.cn/api", "", "", false},
		{"host with a covering provider never needs the fallback", "https://deep.example.com", "", "shallow", true},
		{"shallow base does not cross hosts", "https://api.siliconflow.cn.example.com", "", "", false},
		{"shallow base does not cross schemes", "http://api.siliconflow.cn", "", "", false},
		{"reverse prefix is per segment", "https://api.siliconflow.cn/v", "", "", false},

		// scheme / host / port 归一化。
		{"host is lower-cased and default port is added", "https://api.example.com/v1/chat/completions", "", "mixed-case", true},
		{"explicit default port equals no port", "https://api.example.com:443/v1/models", "", "mixed-case", true},
		{"scheme is case-insensitive", "HTTPS://API.EXAMPLE.COM/v1/x", "", "mixed-case", true},
		{"http default port", "http://api.example.com/v1", "", "http-default", true},
		{"http explicit default port", "http://API.example.com:80/v1", "", "http-default", true},
		{"scheme must match: http base on an https-only host", "http://open.bigmodel.cn/api/paas/v4/x", "", "", false},
		{"scheme must match: same host and port, other scheme", "https://127.0.0.1:1337/v1/x", "", "", false},
		{"port must match default of the other scheme", "https://api.example.com:80/v1", "", "", false},
		{"non-default port is kept", "http://127.0.0.1:1337/v1/chat/completions", "", "custom-port", true},
		{"non-default port differs", "http://127.0.0.1:1338/v1", "", "", false},
		{"non-default port is not the default", "http://127.0.0.1/v1", "", "", false},
		{"userinfo, query and fragment are ignored", "https://user:secret@open.bigmodel.cn/api/paas/v4/chat/completions?alt=json#x", "", "zhipuai", true},

		// 不可能匹配的情况。
		{"unknown host", "https://unknown.example.com/v1", "", "", false},
		{"non-http scheme", "ftp://ftp.example.com/v1/x", "", "", false},
		{"provider api is relative", "${BASE_URL}/v1/chat/completions", "", "", false},
		{"provider api has a bad port", "https://badport.example.com/v1/x", "", "", false},
		{"invalid url: no scheme", "://bad", "", "", false},
		{"invalid url: empty", "", "", "", false},
		{"invalid url: plain word", "not a url", "", "", false},
		{"invalid url: empty host", "https://", "", "", false},
		{"invalid url: bad ipv6", "https://[::1", "", "", false},
		{"invalid url: space in host", "https://exa mple.com/v1", "", "", false},
		{"relative base url", "/v1/chat/completions", "", "", false},
	}
	for _, tc := range cases {
		gotID, gotOK := c.ResolveProvider(tc.baseURL, tc.explicitID)
		if gotID != tc.wantID || gotOK != tc.wantOK {
			t.Errorf("%s: ResolveProvider(%q, %q) = %q, %v; want %q, %v",
				tc.name, tc.baseURL, tc.explicitID, gotID, gotOK, tc.wantID, tc.wantOK)
		}
	}
}

func TestLookup(t *testing.T) {
	c := mustParse(t, parseFixture)
	cases := []struct {
		providerID, modelID string
		wantOK              bool
	}{
		{"alpha", "m-normal", true},
		{"alpha", "m-strings", true},
		{"beta", "m-broken", true},
		{"alpha", "nope", false},
		{"nope", "m-normal", false},
		{"", "", false},
		{"ALPHA", "m-normal", false}, // 精确匹配，不忽略大小写
		{"alpha", "M-NORMAL", false},
	}
	for _, tc := range cases {
		e, ok := c.Lookup(tc.providerID, tc.modelID)
		if ok != tc.wantOK {
			t.Errorf("Lookup(%q, %q) ok = %v, want %v", tc.providerID, tc.modelID, ok, tc.wantOK)
		}
		if ok && (e.ProviderID != tc.providerID || e.ModelID != tc.modelID) {
			t.Errorf("Lookup(%q, %q) returned %+v", tc.providerID, tc.modelID, e)
		}
		if !ok && !reflect.DeepEqual(e, Entry{}) {
			t.Errorf("Lookup miss for (%q, %q) returned non-zero entry %+v", tc.providerID, tc.modelID, e)
		}
	}

	// 返回的 InputModalities 是副本，调用方改不到目录内部。
	first, _ := c.Lookup("alpha", "m-normal")
	first.InputModalities[0] = "tampered"
	second, ok := c.Lookup("alpha", "m-normal")
	if !ok || !reflect.DeepEqual(second.InputModalities, []string{"text", "image"}) {
		t.Errorf("catalog was mutated through Lookup result: %v", second.InputModalities)
	}
}

func TestCatalogConcurrentUse(t *testing.T) {
	c := mustParse(t, parseFixture)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				c.ResolveProvider("https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", "")
				c.ResolveProvider("https://api.example.com/v1/x", "")
				c.Lookup("alpha", "m-normal")
				c.Lookup("missing", "missing")
				c.Info()
			}
		}()
	}
	wg.Wait()
}

func TestNilCatalogIsSafe(t *testing.T) {
	var c *Catalog
	if id, ok := c.ResolveProvider("https://api.example.com/v1", "alpha"); ok || id != "" {
		t.Errorf("nil ResolveProvider = %q, %v", id, ok)
	}
	if e, ok := c.Lookup("alpha", "m-normal"); ok || !reflect.DeepEqual(e, Entry{}) {
		t.Errorf("nil Lookup = %+v, %v", e, ok)
	}
	if got := c.Info(); got != (SourceInfo{}) {
		t.Errorf("nil Info = %+v", got)
	}
}

func TestLoadBuiltinSnapshot(t *testing.T) {
	// 只记录耗时不设阈值：机器差异太大，断言时间只会让测试变脆。
	start := time.Now()
	c, err := LoadBuiltin()
	if err != nil {
		t.Fatalf("LoadBuiltin: %v", err)
	}
	t.Logf("LoadBuiltin (cold): %s", time.Since(start))

	info := c.Info()
	if info.Source != "embedded" {
		t.Errorf("Source = %q, want embedded", info.Source)
	}
	// 抓取时间与 builtin.go 的常量、data/api.json.gz 的实际写入时间（UTC）一致。
	if want := time.Date(2026, 12, 5, 16, 4, 47, 0, time.UTC); !info.FetchedAt.Equal(want) {
		t.Errorf("FetchedAt = %s, want %s", info.FetchedAt, want)
	}
	// 快照不能声称抓取于未来：那会让「多久刷新一次」的判断失真。
	if info.FetchedAt.After(time.Now().Add(time.Hour)) {
		t.Errorf("FetchedAt %s is in the future", info.FetchedAt)
	}
	if info.Providers <= 0 || info.Models <= 0 {
		t.Fatalf("empty embedded catalog: %+v", info)
	}
	t.Logf("embedded snapshot: %s, %d providers, %d models, %d bytes gzipped",
		info.FetchedAt.Format(time.RFC3339), info.Providers, info.Models, len(builtinGZ))
	if again, err := LoadBuiltin(); err != nil || again != c {
		t.Errorf("LoadBuiltin is not cached: same pointer = %v, err = %v", again == c, err)
	}

	// 上游同 host 下按路径前缀最长者区分套餐与按量。
	if id, ok := c.ResolveProvider("https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", ""); !ok || id != "zhipuai-coding-plan" {
		t.Errorf("ResolveProvider(coding) = %q, %v; want zhipuai-coding-plan", id, ok)
	}
	if id, ok := c.ResolveProvider("https://open.bigmodel.cn/api/paas/v4/chat/completions", ""); !ok || id != "zhipuai" {
		t.Errorf("ResolveProvider(pay-as-you-go) = %q, %v; want zhipuai", id, ok)
	}

	cases := []struct {
		providerID, modelID string
		want                Entry
	}{
		{"zhipuai-coding-plan", "glm-5.3", Entry{
			ProviderID: "zhipuai-coding-plan", ModelID: "glm-5.3", Released: "2026-08-14",
			Reasoning: true, ToolCall: true, InputModalities: []string{"text"},
			ContextTokens: 1000000, OutputTokens: 131072,
			HasPrice: false, // 套餐模型：四项单价全 0
		}},
		{"zhipuai-coding-plan", "glm-5.3-flash", Entry{
			ProviderID: "zhipuai-coding-plan", ModelID: "glm-5.3-flash", Released: "2026-08-26",
			Reasoning: true, ToolCall: true, InputModalities: []string{"text", "image", "video", "pdf"},
			ContextTokens: 1000000, OutputTokens: 131072,
			HasPrice: false,
		}},
		{"openai", "gpt-6.1-sol", Entry{
			ProviderID: "openai", ModelID: "gpt-6.1-sol", Released: "2026-09-29",
			Reasoning: true, ToolCall: true, InputModalities: []string{"text", "image", "pdf"},
			ContextTokens: 1050000, OutputTokens: 128000,
			InputPerM: 2, OutputPerM: 10, CacheReadPerM: 0.1, CacheWritePerM: 2.5,
			HasPrice: true, // tiers / context_over_200k 被忽略
		}},
	}
	for _, tc := range cases {
		got, ok := c.Lookup(tc.providerID, tc.modelID)
		if !ok {
			t.Errorf("Lookup(%q, %q) not found", tc.providerID, tc.modelID)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Lookup(%q, %q) =\n  %+v\nwant\n  %+v", tc.providerID, tc.modelID, got, tc.want)
		}
	}
	// 规格行为的直接断言：flash 能收图片，但套餐价格不能被当成免费。
	flash, ok := c.Lookup("zhipuai-coding-plan", "glm-5.3-flash")
	if !ok || !slices.Contains(flash.InputModalities, "image") || flash.HasPrice {
		t.Errorf("glm-5.3-flash = %+v, %v; want image input and HasPrice false", flash, ok)
	}

	raw, err := builtinJSON()
	if err != nil {
		t.Fatalf("builtinJSON: %v", err)
	}
	before := heapInUse()
	start = time.Now()
	parsed, err := Parse(raw)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Parse(embedded bytes): %v", err)
	}
	// 目录只保留紧凑的类型化数据，常驻内存应远小于 6.7 MB 的原文。上限故意放得很宽，
	// 只用来拦住"退化成保留通用 map"这种量级的回退；具体数值仅作记录。
	retained := int64(heapInUse()) - int64(before)
	runtime.KeepAlive(parsed) // 两次读数之间原文和结果都必须存活，差值才是目录本身
	runtime.KeepAlive(raw)
	t.Logf("Parse(%d bytes): %s; one parsed catalog retains %.2f MB (%d bytes per model)",
		len(raw), elapsed, float64(retained)/1e6, retained/int64(info.Models))
	if retained > 32<<20 {
		t.Errorf("parsed catalog retains %d bytes, want a compact in-memory representation", retained)
	}
	if parsed.Info().Source != "" || !parsed.Info().FetchedAt.IsZero() {
		t.Errorf("Parse must not invent source info: %+v", parsed.Info())
	}
	if parsed.Info().Providers != info.Providers || parsed.Info().Models != info.Models {
		t.Errorf("Parse(embedded bytes) = %+v, want same counts as %+v", parsed.Info(), info)
	}
}

func BenchmarkParse(b *testing.B) {
	raw, err := builtinJSON()
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := Parse(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResolveProvider(b *testing.B) {
	c, err := LoadBuiltin()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for range b.N {
		c.ResolveProvider("https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", "")
	}
}

func BenchmarkLookup(b *testing.B) {
	c, err := LoadBuiltin()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for range b.N {
		c.Lookup("zhipuai-coding-plan", "glm-5.3")
	}
}
