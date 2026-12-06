package provider

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/nightgopher/easygateway/internal/corspolicy"
	"gopkg.in/yaml.v3"
)

// messyTestYAML 集中了真实配置里让「解析后重新编码」失真的写法：provider 之间的空行、
// 对齐的行尾注释、后面跟空行的注释块、键同一行上的流式序列。下面的用例都按
// 「只允许哪些行变化」逐字节比对。
const messyTestYAML = `# 模型提供商配置
# 命名规则说明
#
# 留空保留所有网页来源均可跨域访问；配置后仅放行这些 HTTP(S) origin。
cors:
  allowed_origins: []

providers:
  # 出口声明（proxy 字段）：走不走代理是每家自己的显式配置。
  - name: glm
    type: openai
    url: https://glm.invalid/api/coding/paas/v4/chat/completions
    allow_no_key: true
    models:
      - id: glm-5.3
        # 始终思考模型：上游不接受 thinking:disabled
        capabilities: [text, tool_calling, streaming]
      - id: glm-5.3-flash
        capabilities: [text, vision, tool_calling, streaming]
        input_modalities: [text, image]

  # 订阅类上游（这里用 openai 类型代替，布局相同）。
  - name: gpt
    type: openai
    url: https://gpt.invalid/v1/chat/completions
    allow_no_key: true
    models:
      - id: gpt-6.1-sol
        aliases:
          - "gpt-6.1"     # 短名
          - "sol-6.1"     # 代号
        capabilities: [text, vision, tool_calling, streaming]
        input_modalities: [text, image]
        max_input_tokens: 272000
        max_output_tokens: 128000

  # 账号渠道（minimax/cline/lobster/gemini/codebuddy/workbuddy/trae/loomy/
  # raccoon/opencode）暂未使用（本机无登录凭据），provider 条目已移除以精简
  # 模型目录。需要时把对应 type: channel 的 provider 条目加回来。

  # 免费档
  - name: jev-free
    type: systemone
    url: https://opencode.invalid/inference/systemone/v1/systemone
    allow_no_key: true
    models:
      - id: jev-1.13-free
        protocol: systemone
        capabilities: [systemone]
        input_modalities: [text]
        description: "结构化判断。"

chains:
  # 唯一对外入口。按能力从强到弱排列，任一档失败都自动降级到下一档。
  coding:
    - glm-5.3
    - glm-5.3-flash   # 图片请求落在这档
    # 备用档
    - gpt-6.1-sol
  light: [jev-1.13-free]
`

const messyCodingBlock = `  coding:
    - glm-5.3
    - glm-5.3-flash   # 图片请求落在这档
    # 备用档
    - gpt-6.1-sol
`

func messyReloader(t *testing.T) (*ConfigReloader, string) {
	t.Helper()
	path := writeTempProvidersConfig(t, messyTestYAML)
	reloader := NewConfigReloader(NewRouter(nil), path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	return reloader, path
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func expectText(t *testing.T, path, want, what string) {
	t.Helper()
	if got := readText(t, path); got != want {
		t.Fatalf("%s: unexpected file content\n--- got ---\n%s\n--- want ---\n%s", what, got, want)
	}
}

func withCoding(block string) string {
	return strings.Replace(messyTestYAML, messyCodingBlock, block, 1)
}

// 重排只动被改的那几行：成员带着自己的行尾注释走，独立注释留在原位，文件其余
// 部分（空行、对齐、注释块、流式链）逐字节不变。
func TestChainEditTouchesOnlyTheEditedLines(t *testing.T) {
	reloader, path := messyReloader(t)
	if err := reloader.UpdateChains(map[string][]string{"coding": {"gpt-6.1-sol", "glm-5.3-flash", "glm-5.3"}}); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, withCoding(`  coding:
    - gpt-6.1-sol
    - glm-5.3-flash   # 图片请求落在这档
    # 备用档
    - glm-5.3
`), "reorder")
}

// 增删成员：新成员沿用原条目的缩进接在后面，删掉的成员带走自己那一行。
func TestChainEditAddsAndRemovesMembers(t *testing.T) {
	reloader, path := messyReloader(t)
	if err := reloader.UpdateChains(map[string][]string{"coding": {"glm-5.3-flash", "gpt-6.1-sol", "jev-1.13-free"}}); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, withCoding(`  coding:
    - glm-5.3-flash   # 图片请求落在这档
    - gpt-6.1-sol
    # 备用档
    - jev-1.13-free
`), "add and remove")
	if got := chainOrder(t, reloader.router, "coding"); !sameOrder([]string{"glm-5.3-flash", "gpt-6.1-sol", "jev-1.13-free"}, got) {
		t.Fatalf("runtime order = %v", got)
	}
}

// 流式链改完仍是流式，同一行上的内容只换方括号里的部分。
func TestFlowChainKeepsItsLine(t *testing.T) {
	reloader, path := messyReloader(t)
	if err := reloader.UpdateChains(map[string][]string{"light": {"gpt-6.1-sol", "jev-1.13-free"}}); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, strings.Replace(messyTestYAML, "  light: [jev-1.13-free]\n", "  light: [gpt-6.1-sol, jev-1.13-free]\n", 1), "flow chain")
}

// 存了又删：文件逐字节回到原样。中间切换过方案也不留痕迹。
func TestProfileSaveApplyDeleteRestoresTheFileByteForByte(t *testing.T) {
	reloader, path := messyReloader(t)
	original := messyTestYAML
	profileBlock := `
profiles:
  日常:
    coding:
      - glm-5.3
      - glm-5.3-flash
      - gpt-6.1-sol
    light:
      - jev-1.13-free
`
	if err := reloader.SaveProfile("日常", map[string][]string{"coding": {"glm-5.3", "glm-5.3-flash", "gpt-6.1-sol"}, "light": {"jev-1.13-free"}}); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, original+profileBlock, "new profile section")

	if err := reloader.SaveProfile("省钱", map[string][]string{"coding": {"gpt-6.1-sol", "glm-5.3"}}); err != nil {
		t.Fatal(err)
	}
	twoProfiles := original + profileBlock + `  省钱:
    coding:
      - gpt-6.1-sol
      - glm-5.3
`
	expectText(t, path, twoProfiles, "second profile")

	if err := reloader.ApplyProfile("省钱"); err != nil {
		t.Fatal(err)
	}
	// 切换之后链就是方案里的顺序；此后每一步的期望都以它为基准。
	appliedOriginal := withCoding(`  coding:
    - gpt-6.1-sol
    - glm-5.3
    # 备用档
`)
	applied := appliedOriginal + profileBlock + `  省钱:
    coding:
      - gpt-6.1-sol
      - glm-5.3
`
	expectText(t, path, applied, "applied profile")
	if got := reloader.ActiveProfile(); got != "省钱" {
		t.Fatalf("active profile = %q", got)
	}

	// 覆盖已有方案：键行保留，只有它的值变化。
	if err := reloader.SaveProfile("省钱", map[string][]string{"coding": {"glm-5.3"}}); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, appliedOriginal+profileBlock+"  省钱:\n    coding:\n      - glm-5.3\n", "overwritten profile")

	if err := reloader.DeleteProfile("省钱"); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, appliedOriginal+profileBlock, "deleted second profile")
	if err := reloader.DeleteProfile("日常"); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, appliedOriginal, "deleted last profile")
	// 链保持切换后的顺序：删方案只删快照。
	if got := fileChains(t, path).Chains["coding"]; !sameOrder([]string{"gpt-6.1-sol", "glm-5.3"}, got) {
		t.Fatalf("chains after deleting profiles = %v", got)
	}
}

// 手写进文件的方案：删除时连同紧贴它的注释块一起移除，不碰别的方案和注释。
func TestProfileDeleteRemovesItsOwnCommentBlock(t *testing.T) {
	handwritten := strings.Replace(messyTestYAML, "chains:\n", `# 命名方案
profiles:
  # 日常用：先走主力模型
  日常:
    coding: [glm-5.3]
  # 省钱
  省钱:
    coding: [gpt-6.1-sol]
chains:
`, 1)
	path := writeTempProvidersConfig(t, handwritten)
	reloader := NewConfigReloader(NewRouter(nil), path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := reloader.DeleteProfile("日常"); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, strings.Replace(handwritten, "  # 日常用：先走主力模型\n  日常:\n    coding: [glm-5.3]\n", "", 1), "delete middle profile")
	if err := reloader.DeleteProfile("省钱"); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, messyTestYAML, "delete last hand-written profile")
}

// CORS：空的流式列表变成有内容的流式列表，清空后回到原样；块式列表同理。
func TestCORSEditKeepsEverythingExceptTheOrigins(t *testing.T) {
	reloader, path := messyReloader(t)
	policy := corspolicy.New()
	reloader.SetCORSPolicy(policy)
	if _, err := reloader.UpdateCORS([]string{"https://a.example", "https://b.example"}); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, strings.Replace(messyTestYAML, "  allowed_origins: []\n", "  allowed_origins: [https://a.example, https://b.example]\n", 1), "flow origins")
	if _, err := reloader.UpdateCORS(nil); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, messyTestYAML, "emptied flow origins")

	block := strings.Replace(messyTestYAML, "  allowed_origins: []\n", "  allowed_origins:\n    - https://a.example   # 本地\n    - https://b.example\n", 1)
	path = writeTempProvidersConfig(t, block)
	reloader = NewConfigReloader(NewRouter(nil), path, nil, nil)
	reloader.SetCORSPolicy(corspolicy.New())
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, err := reloader.UpdateCORS([]string{"https://b.example", "https://a.example"}); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, strings.Replace(messyTestYAML, "  allowed_origins: []\n", "  allowed_origins:\n    - https://b.example\n    - https://a.example   # 本地\n", 1), "block origins reordered")
	if _, err := reloader.UpdateCORS(nil); err != nil {
		t.Fatal(err)
	}
	expectText(t, path, messyTestYAML, "emptied block origins")
}

// 行尾风格与「文件末尾有没有换行」都属于原文，改完保持不变。
func TestEditsKeepLineEndingsAndMissingFinalNewline(t *testing.T) {
	crlf := strings.ReplaceAll(strings.TrimSuffix(messyTestYAML, "\n"), "\n", "\r\n")
	path := writeTempProvidersConfig(t, crlf)
	reloader := NewConfigReloader(NewRouter(nil), path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := reloader.UpdateChains(map[string][]string{"coding": {"gpt-6.1-sol", "glm-5.3-flash", "glm-5.3"}}); err != nil {
		t.Fatal(err)
	}
	got := readText(t, path)
	if strings.Contains(strings.ReplaceAll(got, "\r\n", ""), "\n") || !strings.HasSuffix(got, "    - glm-5.3\r\n  light: [jev-1.13-free]") {
		t.Fatalf("CRLF or missing final newline not kept:\n%q", got)
	}
	if !strings.Contains(got, "    - glm-5.3-flash   # 图片请求落在这档\r\n    # 备用档\r\n") {
		t.Fatalf("member line comment did not follow its member:\n%q", got)
	}
}

// 直接驱动编辑器，覆盖经管理 API 到不了的布局。
func TestYAMLEditorLayouts(t *testing.T) {
	edit := func(source string, edit func(*yamlEditor) error) (string, error) {
		out, err := editYAML([]byte(source), edit)
		return string(out), err
	}
	chains := func(e *yamlEditor, name string, values []string) error {
		_, node := yamlMapEntry(e.root, "chains")
		return e.setSequence(node, name, values)
	}

	// 同一行上中文键名之后跟着流式序列：列号按字符计，要换算成字节下标。
	got, err := edit("chains:\n  \"省钱\": [a, b]   # 注释\n", func(e *yamlEditor) error { return chains(e, "省钱", []string{"b", "a"}) })
	if err != nil || got != "chains:\n  \"省钱\": [b, a]   # 注释\n" {
		t.Fatalf("flow after non-ASCII key = %q, %v", got, err)
	}
	// 写在下一行的流式序列：新内容原位写回它自己那一行，跨行的收成一行。
	got, err = edit("chains:\n  coding:\n    [a,\n     b]\n  other: [x]\n", func(e *yamlEditor) error { return chains(e, "coding", []string{"b", "a"}) })
	if err != nil || got != "chains:\n  coding:\n    [b, a]\n  other: [x]\n" {
		t.Fatalf("multi-line flow = %q, %v", got, err)
	}
	// 只有键、值为空：成员补在键行之后；写成 null 或带注释的键行也整理干净。
	got, err = edit("chains:\n  coding: null   # 待填\n  other: [x]\n", func(e *yamlEditor) error { return chains(e, "coding", []string{"a"}) })
	if err != nil || got != "chains:\n  coding:   # 待填\n    - a\n  other: [x]\n" {
		t.Fatalf("null value = %q, %v", got, err)
	}
	// 会被当成数字、布尔或带特殊字符的成员必须加引号：往返之后仍是同样的字符串。
	tricky := []string{"3", "true", "1.5", "null", "a: b", "#x", "", "gpt-6.1-sol"}
	got, err = edit("chains:\n  coding: [a]\n", func(e *yamlEditor) error { return chains(e, "coding", tricky) })
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Chains map[string][]string `yaml:"chains"`
	}
	if err := yaml.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("%q does not parse: %v", got, err)
	}
	if !sameStrings(parsed.Chains["coding"], tricky) {
		t.Fatalf("members changed type or value: %q -> %q", got, parsed.Chains["coding"])
	}
	// 多行文本写法的成员没法原位替换：明确拒绝，不猜。
	_, err = edit("chains:\n  coding:\n    - |\n      a\n", func(e *yamlEditor) error { return chains(e, "coding", []string{"b"}) })
	if !errors.Is(err, errYAMLLayout) {
		t.Fatalf("multi-line member: err = %v", err)
	}
	// 没闭合的流式序列同样拒绝。
	_, err = edit("chains:\n  coding: [a, b\n", func(e *yamlEditor) error { return chains(e, "coding", []string{"b"}) })
	if !errors.Is(err, errYAMLLayout) && err == nil {
		t.Fatalf("unterminated flow: err = %v", err)
	}
	// 空映射无处安放新键。
	_, err = edit("chains: {}\n", func(e *yamlEditor) error {
		_, node := yamlMapEntry(e.root, "chains")
		return e.setSequence(node, "coding", []string{"a"})
	})
	if !errors.Is(err, errYAMLLayout) {
		t.Fatalf("empty flow mapping: err = %v", err)
	}
	// 方案不存在时删除报 ErrProfileNotFound。
	_, err = edit(messyTestYAML, func(e *yamlEditor) error { return e.removeProfile("没有") })
	if !errors.Is(err, ErrProfileNotFound) {
		t.Fatalf("remove missing profile: err = %v", err)
	}
	// 文件末尾的空行留到最后，新段插在最后一个非空行之后。
	got, err = edit("chains:\n  coding: [a]\n\n\n", func(e *yamlEditor) error {
		return e.setProfile("日常", map[string][]string{"coding": {"a"}})
	})
	if err != nil || got != "chains:\n  coding: [a]\n\nprofiles:\n  日常:\n    coding:\n      - a\n\n\n" {
		t.Fatalf("trailing blank lines = %q, %v", got, err)
	}
}

// flowEnd 认得引号里的括号与注释里的括号。
func TestFlowEndSkipsQuotedAndCommentedBrackets(t *testing.T) {
	lines := []string{`  a: ["x[y", 'it''s]']  # not [this`, `  b: 1`}
	l, c, ok := flowEnd(lines, 0, 5)
	if !ok || l != 0 || c != 21 {
		t.Fatalf("flowEnd = %d,%d,%v", l, c, ok)
	}
	if _, _, ok := flowEnd([]string{`  a: ["x`}, 0, 5); ok {
		t.Fatal("unterminated flow reported as closed")
	}
}
