package provider

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrProfileNotFound 表示 providers.yaml 里没有这个方案。
var ErrProfileNotFound = errors.New("profile not found")

// Profile 是一份命名方案：若干条链的顺序快照。Active 表示方案的每一条链都与
// 当前生效的 chains 完全一致。
type Profile struct {
	Name   string              `json:"name"`
	Chains map[string][]string `json:"chains"`
	Active bool                `json:"active"`
}

// readConfig 读取并解析当前的 providers.yaml。
func (r *ConfigReloader) readConfig() ([]byte, *ProvidersConfig, error) {
	data, err := os.ReadFile(r.path)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := parseProvidersConfig(data)
	if err != nil {
		return nil, nil, err
	}
	return data, cfg, nil
}

// AppliedConfig 返回最近一次成功应用的配置副本，供管理面判断「哪个方案正处于
// 激活状态」。尚未应用过时返回 nil。
func (r *ConfigReloader) AppliedConfig() *ProvidersConfig {
	r.mu.Lock()
	defer r.mu.Unlock()
	applied := r.applied
	if applied == nil {
		return nil
	}
	copied := *applied
	copied.Chains = make(map[string][]string, len(applied.Chains))
	for name, members := range applied.Chains {
		copied.Chains[name] = append([]string(nil), members...)
	}
	copied.Profiles = make(map[string]map[string][]string, len(applied.Profiles))
	for name, chains := range applied.Profiles {
		profileCopy := make(map[string][]string, len(chains))
		for chain, members := range chains {
			profileCopy[chain] = append([]string(nil), members...)
		}
		copied.Profiles[name] = profileCopy
	}
	return &copied
}

// UpdateChains 把若干条链的新顺序写回 providers.yaml 并立即应用。只接受文件里
// 已定义的链：代码注册或按模型自动生成的单成员链没有可持久化的落点。
func (r *ConfigReloader) UpdateChains(chains map[string][]string) error {
	if len(chains) == 0 {
		return errors.New("no chains given")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshEnvOverlay()
	data, cfg, err := r.readConfig()
	if err != nil {
		return err
	}
	for name := range chains {
		if _, ok := cfg.Chains[name]; !ok {
			return fmt.Errorf("route %s is not defined in providers.yaml; only configured chains can be saved", name)
		}
	}
	return r.writeChains(data, cfg, chains)
}

// SaveProfile 新建或覆盖一个方案并落盘。成员按 chains 的规则校验，写不回 chains
// 的方案在保存时就被拒绝。
func (r *ConfigReloader) SaveProfile(name string, chains map[string][]string) error {
	if name == "" || len(chains) == 0 {
		return errors.New("profile name and at least one chain are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshEnvOverlay()
	data, cfg, err := r.readConfig()
	if err != nil {
		return err
	}
	if cfg.Profiles == nil {
		cfg.Profiles = map[string]map[string][]string{}
	}
	saved := make(map[string][]string, len(chains))
	for chain, members := range chains {
		saved[chain] = append([]string(nil), members...)
	}
	cfg.Profiles[name] = saved
	candidate, err := r.prepare(cfg)
	if err != nil {
		return err
	}
	next, err := editYAML(data, func(editor *yamlEditor) error { return editor.setProfile(name, saved) })
	if err != nil {
		return err
	}
	if err := verifyEditedConfig(next, cfg); err != nil {
		return err
	}
	if err := r.commitConfig(data, next); err != nil {
		return err
	}
	r.apply(candidate)
	return nil
}

// DeleteProfile 从 providers.yaml 删除一个方案。当前生效的链不受影响。
func (r *ConfigReloader) DeleteProfile(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshEnvOverlay()
	data, cfg, err := r.readConfig()
	if err != nil {
		return err
	}
	if _, ok := cfg.Profiles[name]; !ok {
		return fmt.Errorf("%w: %s", ErrProfileNotFound, name)
	}
	delete(cfg.Profiles, name)
	candidate, err := r.prepare(cfg)
	if err != nil {
		return err
	}
	next, err := editYAML(data, func(editor *yamlEditor) error { return editor.removeProfile(name) })
	if err != nil {
		return err
	}
	if err := verifyEditedConfig(next, cfg); err != nil {
		return err
	}
	if err := r.commitConfig(data, next); err != nil {
		return err
	}
	r.apply(candidate)
	return nil
}

// ApplyProfile 把方案的链写回 chains 并立即生效：客户端只调用链名，所以切换方案
// 不需要改任何客户端配置。方案里没提到的链保持原样。
func (r *ConfigReloader) ApplyProfile(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshEnvOverlay()
	data, cfg, err := r.readConfig()
	if err != nil {
		return err
	}
	profile, ok := cfg.Profiles[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrProfileNotFound, name)
	}
	return r.writeChains(data, cfg, profile)
}

// Profiles 列出 providers.yaml 里的方案（按名字排序），并标出与当前生效的链完全
// 一致的那个。尚未成功应用过配置时没有方案算激活。
func (r *ConfigReloader) Profiles() []Profile {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, cfg, err := r.readConfig()
	if err != nil {
		return []Profile{}
	}
	applied := r.applied
	names := make([]string, 0, len(cfg.Profiles))
	for name := range cfg.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Profile, 0, len(names))
	for _, name := range names {
		out = append(out, Profile{Name: name, Chains: cfg.Profiles[name], Active: profileActive(applied, cfg.Profiles[name])})
	}
	return out
}

func profileActive(applied *ProvidersConfig, profile map[string][]string) bool {
	if applied == nil || len(profile) == 0 {
		return false
	}
	for chain, members := range profile {
		current, ok := applied.Chains[chain]
		if !ok || len(current) != len(members) {
			return false
		}
		for i := range members {
			if current[i] != members[i] {
				return false
			}
		}
	}
	return true
}

// ActiveProfile 返回当前激活的方案名；没有方案或链已被手工改动过时返回空串。
func (r *ConfigReloader) ActiveProfile() string {
	for _, profile := range r.Profiles() {
		if profile.Active {
			return profile.Name
		}
	}
	return ""
}

// writeChains 把 chains 写进 cfg，然后校验、落盘并应用。校验的对象必须是即将落盘
// 的那份配置：否则非法成员会被写进文件，而运行时仍停留在旧配置上。任何一步失败都
// 保持文件与运行时配置不变。
func (r *ConfigReloader) writeChains(original []byte, cfg *ProvidersConfig, chains map[string][]string) error {
	if cfg.Chains == nil {
		cfg.Chains = map[string][]string{}
	}
	for name, members := range chains {
		cfg.Chains[name] = append([]string(nil), members...)
	}
	candidate, err := r.prepare(cfg)
	if err != nil {
		return err
	}
	next, err := editYAML(original, func(editor *yamlEditor) error {
		_, chainsNode := yamlMapEntry(editor.root, "chains")
		if chainsNode == nil || chainsNode.Kind != yaml.MappingNode {
			return fmt.Errorf("%w: chains is not a block mapping", errYAMLLayout)
		}
		for _, name := range sortedKeys(chains) {
			if err := editor.setSequence(chainsNode, name, chains[name]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := verifyEditedConfig(next, cfg); err != nil {
		return err
	}
	if err := r.commitConfig(original, next); err != nil {
		return err
	}
	r.apply(candidate)
	return nil
}

// commitConfig 在落盘前确认文件没有被别人改过，再原子写入。
func (r *ConfigReloader) commitConfig(original, next []byte) error {
	current, err := os.ReadFile(r.path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, original) {
		return fmt.Errorf("providers.yaml changed while editing; reload and retry")
	}
	return writeConfigAtomic(r.path, next)
}

func sortedKeys[V any](mapping map[string]V) []string {
	keys := make([]string, 0, len(mapping))
	for key := range mapping {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// detectYAMLIndent 取原文第一个缩进行的首部空格数（常见为 2 或 4）；原文没有缩进
// 时按 2 处理。新写入的内容按它缩进。
func detectYAMLIndent(original []byte) int {
	for _, line := range strings.Split(string(original), "\n") {
		trimmed := strings.TrimLeft(line, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" || trimmed == line {
			continue
		}
		if indent := len(line) - len(trimmed); indent > 0 {
			return indent
		}
	}
	return 2
}
