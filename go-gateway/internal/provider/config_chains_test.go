package provider

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
)

const chainsTestYAML = `# 模型提供商配置
# 命名规则说明
cors:
  allowed_origins: []
providers:
  - name: test
    type: openai
    url: https://chains.invalid/v1/chat/completions
    allow_no_key: true
    models:
      - id: a
        capabilities: [text, streaming]
      - id: b
        capabilities: [text, streaming]
      - id: c
        capabilities: [text, streaming]
chains:
  # 唯一对外入口，按能力从强到弱排列。
  coding:
    - a
    - b
    - c
  # 轻量链
  light: [b]
`

func chainOrder(t *testing.T, router *Router, model string) []string {
	t.Helper()
	chain, err := router.Route(model)
	if err != nil {
		t.Fatalf("route %s: %v", model, err)
	}
	order := make([]string, 0, len(chain))
	for _, p := range chain {
		bound, ok := p.(BoundModelProvider)
		if !ok {
			t.Fatalf("provider in chain %s is not bound to a model", model)
		}
		order = append(order, bound.BoundModel())
	}
	return order
}

func sameOrder(want, got []string) bool {
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if want[i] != got[i] {
			return false
		}
	}
	return true
}

func fileChains(t *testing.T, path string) *ProvidersConfig {
	t.Helper()
	cfg, err := LoadProvidersConfig(path)
	if err != nil {
		t.Fatalf("load %s: %v", path, err)
	}
	return cfg
}

func TestUpdateChainsPersistsOrderAndKeepsComments(t *testing.T) {
	path := writeTempProvidersConfig(t, chainsTestYAML)
	router := NewRouter(nil)
	reloader := NewConfigReloader(router, path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := reloader.UpdateChains(map[string][]string{"coding": {"c", "a", "b"}}); err != nil {
		t.Fatal(err)
	}

	// 顺序进了文件：此后任何一次重载（包括重启）读到的都是新顺序。
	if got := fileChains(t, path).Chains["coding"]; !sameOrder([]string{"c", "a", "b"}, got) {
		t.Fatalf("file order = %v, want [c a b]", got)
	}
	if got := chainOrder(t, router, "coding"); !sameOrder([]string{"c", "a", "b"}, got) {
		t.Fatalf("runtime order = %v, want [c a b]", got)
	}
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := chainOrder(t, router, "coding"); !sameOrder([]string{"c", "a", "b"}, got) {
		t.Fatalf("order lost after reload: %v", got)
	}

	// 注释、键序与其他键原样保留；没被改的链保持流式写法，被改的链保持块式写法。
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, kept := range []string{"# 模型提供商配置", "# 唯一对外入口，按能力从强到弱排列。", "# 轻量链", "light: [b]"} {
		if !strings.Contains(text, kept) {
			t.Fatalf("comment or sibling chain lost after edit: %q\n%s", kept, text)
		}
	}
	if !regexp.MustCompile(`(?m)^  coding:\n    - c\n    - a\n    - b$`).MatchString(text) {
		t.Fatalf("coding chain not rewritten in place:\n%s", text)
	}
	if got := fileChains(t, path).Chains["light"]; !sameOrder([]string{"b"}, got) {
		t.Fatalf("sibling chain changed: %v", got)
	}
}

func TestUpdateChainsKeepsFlowStyleSequence(t *testing.T) {
	path := writeTempProvidersConfig(t, strings.ReplaceAll(chainsTestYAML, "  light: [b]", "  light: [b, a]"))
	router := NewRouter(nil)
	reloader := NewConfigReloader(router, path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := reloader.UpdateChains(map[string][]string{"light": {"a", "b"}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^  light: \[a, b\]$`).MatchString(string(data)) {
		t.Fatalf("flow style not preserved:\n%s", data)
	}
}

func TestUpdateChainsRejectsWithoutTouchingFile(t *testing.T) {
	path := writeTempProvidersConfig(t, chainsTestYAML)
	router := NewRouter(nil)
	reloader := NewConfigReloader(router, path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]map[string][]string{
		"chain not in file":     {"nope": {"a"}},
		"unknown member":        {"coding": {"a", "ghost"}},
		"duplicate member":      {"coding": {"a", "a", "b"}},
		"empty chain":           {"coding": {}},
		"per-model auto chain":  {"a": {"a"}},
		"empty request (no-op)": {},
	}
	for name, chains := range cases {
		if err := reloader.UpdateChains(chains); err == nil {
			t.Fatalf("%s: update accepted", name)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("rejected updates must not modify providers.yaml")
	}
	if got := chainOrder(t, router, "coding"); !sameOrder([]string{"a", "b", "c"}, got) {
		t.Fatalf("rejected updates changed the runtime order: %v", got)
	}
}

func TestProfilesSaveApplyDeleteAndActiveState(t *testing.T) {
	path := writeTempProvidersConfig(t, chainsTestYAML)
	router := NewRouter(nil)
	reloader := NewConfigReloader(router, path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := reloader.ActiveProfile(); got != "" {
		t.Fatalf("no profile defined yet, active = %q", got)
	}

	if err := reloader.SaveProfile("省钱", map[string][]string{"coding": {"c", "b", "a"}}); err != nil {
		t.Fatal(err)
	}
	profiles := reloader.Profiles()
	if len(profiles) != 1 || profiles[0].Name != "省钱" || profiles[0].Active {
		t.Fatalf("profiles after save = %+v", profiles)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "profiles:") || !strings.Contains(string(data), "省钱:") {
		t.Fatalf("profile not written:\n%s", data)
	}
	// 只保存方案不切换：当前链不变。
	if got := chainOrder(t, router, "coding"); !sameOrder([]string{"a", "b", "c"}, got) {
		t.Fatalf("saving a profile must not switch chains: %v", got)
	}

	if err := reloader.ApplyProfile("省钱"); err != nil {
		t.Fatal(err)
	}
	if got := chainOrder(t, router, "coding"); !sameOrder([]string{"c", "b", "a"}, got) {
		t.Fatalf("profile not applied: %v", got)
	}
	if got := reloader.ActiveProfile(); got != "省钱" {
		t.Fatalf("active profile = %q, want 省钱", got)
	}

	// 激活状态完全由文件推导：换一个重载器（等价于重启）读到的仍是同一个方案。
	restarted := NewConfigReloader(NewRouter(nil), path, nil, nil)
	if _, err := restarted.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := restarted.ActiveProfile(); got != "省钱" {
		t.Fatalf("active profile after restart = %q, want 省钱", got)
	}

	// 手工重排之后没有任何方案与当前链一致，回到「自定义」。
	if err := reloader.UpdateChains(map[string][]string{"coding": {"a", "c", "b"}}); err != nil {
		t.Fatal(err)
	}
	if got := reloader.ActiveProfile(); got != "" {
		t.Fatalf("manual reorder must leave no active profile, got %q", got)
	}

	if err := reloader.DeleteProfile("省钱"); err != nil {
		t.Fatal(err)
	}
	if profiles := reloader.Profiles(); len(profiles) != 0 {
		t.Fatalf("profile not deleted: %+v", profiles)
	}
	if err := reloader.DeleteProfile("省钱"); !errors.Is(err, ErrProfileNotFound) {
		t.Fatalf("deleting a missing profile: %v", err)
	}
	if err := reloader.ApplyProfile("省钱"); !errors.Is(err, ErrProfileNotFound) {
		t.Fatalf("applying a missing profile: %v", err)
	}
	if got := fileChains(t, path).Chains["coding"]; !sameOrder([]string{"a", "c", "b"}, got) {
		t.Fatalf("deleting a profile must keep chains: %v", got)
	}
}

func TestProfilesRejectWhatCannotBeWrittenBack(t *testing.T) {
	path := writeTempProvidersConfig(t, chainsTestYAML)
	reloader := NewConfigReloader(NewRouter(nil), path, nil, nil)
	if _, err := reloader.Reload(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		name   string
		chains map[string][]string
	}{
		"empty name":          {name: "", chains: map[string][]string{"coding": {"a"}}},
		"no chains":           {name: "x", chains: nil},
		"unknown member":      {name: "x", chains: map[string][]string{"coding": {"ghost"}}},
		"duplicate member":    {name: "x", chains: map[string][]string{"coding": {"a", "a"}}},
		"empty chain":         {name: "x", chains: map[string][]string{"coding": {}}},
		"chain shadows model": {name: "x", chains: map[string][]string{"a": {"a"}}},
	}
	for label, tc := range cases {
		if err := reloader.SaveProfile(tc.name, tc.chains); err == nil {
			t.Fatalf("%s: profile accepted", label)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("rejected profiles must not modify providers.yaml")
	}
}

// 手写进文件的方案与 chains 走同一套校验：引用不存在的 provider 实例时整份配置
// 拒绝加载，而不是等切换方案时才暴露。
func TestProfilesWithUnknownMemberFailValidation(t *testing.T) {
	broken := strings.ReplaceAll(chainsTestYAML, "chains:\n", "profiles:\n  坏方案:\n    coding: [a, ghost]\nchains:\n")
	path := writeTempProvidersConfig(t, broken)
	cfg, err := LoadProvidersConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	report := ValidateProvidersConfig(cfg, ValidationOptions{})
	if err := report.Err(); err == nil {
		t.Fatal("profile with unknown member passed validation")
	}
	found := false
	for _, d := range report.Diagnostics {
		if d.Path == "profiles.坏方案.coding" && strings.Contains(d.Message, "ghost") {
			found = true
		}
	}
	if !found {
		t.Fatalf("diagnostic does not point at the profile chain: %+v", report.Diagnostics)
	}
}
