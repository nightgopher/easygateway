package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/nightgopher/easygateway/internal/configbundle"
	"github.com/nightgopher/easygateway/internal/provider"
)

const (
	// configPassphraseEnv 是加密口令的环境变量。口令只从环境变量或标准输入读，
	// 不做成命令行参数：参数会留在 shell 历史和进程列表里。
	configPassphraseEnv = "EASYGATEWAY_CONFIG_PASSPHRASE"
	configProvidersFile = "providers.yaml"
	configEnvFile       = ".env"
)

// resolveConfigDir 定位配置目录：显式 --dir 优先，其次是能找到的 providers.yaml
// 所在目录，最后是当前目录。
func resolveConfigDir(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if path := resolveProvidersPath(""); path != "" {
		return filepath.Dir(path)
	}
	return "."
}

func readConfigPassphrase(fromStdin bool, stdin io.Reader) (string, error) {
	if value := os.Getenv(configPassphraseEnv); value != "" {
		return value, nil
	}
	if !fromStdin {
		return "", fmt.Errorf("a passphrase is required: set %s or pass --passphrase-stdin", configPassphraseEnv)
	}
	line, err := io.ReadAll(io.LimitReader(stdin, 4096))
	if err != nil {
		return "", err
	}
	passphrase := strings.TrimRight(string(line), "\r\n")
	if passphrase == "" {
		return "", errors.New("passphrase must not be empty")
	}
	return passphrase, nil
}

// configExportCommand 把 providers.yaml 与 .env 加密打包成一个文件。
func configExportCommand(args []string, stdin io.Reader, out io.Writer) error {
	flags := flag.NewFlagSet("config export", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	dir := flags.String("dir", "", "Directory holding providers.yaml and .env (default: where providers.yaml is found, else the current directory)")
	target := flags.String("out", "", "Output file (default: ./easygateway-config-<timestamp>.egcfg)")
	fromStdin := flags.Bool("passphrase-stdin", false, "Read the passphrase from standard input")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	passphrase, err := readConfigPassphrase(*fromStdin, stdin)
	if err != nil {
		return err
	}
	configDir := resolveConfigDir(*dir)
	data, err := os.ReadFile(filepath.Join(configDir, configProvidersFile))
	if err != nil {
		return fmt.Errorf("read %s: %w (pass --dir PATH)", filepath.Join(configDir, configProvidersFile), err)
	}
	// 导出前校验结构，免得把一份写坏的配置搬到别的机器。
	cfg, err := provider.ParseProvidersConfig(data)
	if err != nil {
		return fmt.Errorf("%s is invalid: %w", filepath.Join(configDir, configProvidersFile), err)
	}
	files := map[string]string{configProvidersFile: string(data)}
	envData, err := os.ReadFile(filepath.Join(configDir, configEnvFile))
	switch {
	case err == nil:
		files[configEnvFile] = string(envData)
	case errors.Is(err, os.ErrNotExist):
		// 没有 .env 是合法的：密钥可以全部来自进程环境。
	default:
		return err
	}
	encrypted, err := configbundle.Encrypt(files, time.Now(), passphrase)
	if err != nil {
		return err
	}
	output := *target
	if output == "" {
		output = fmt.Sprintf("easygateway-config-%s.egcfg", time.Now().Format("20060102-150405"))
	}
	// O_EXCL：不覆盖已有文件，导出是纯新增操作。
	f, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("write %s: %w", output, err)
	}
	if _, err := f.Write(encrypted); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", output, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", output, err)
	}
	fmt.Fprintf(out, "已加密导出到 %s：%d 个 provider / %d 条链 / %d 个方案\n", output, len(cfg.Providers), len(cfg.Chains), len(cfg.Profiles))
	contents := "包含 providers.yaml（目录里没有 .env）"
	if _, hasEnv := files[configEnvFile]; hasEnv {
		contents = "包含 providers.yaml 与 .env（含 API Key）"
	}
	fmt.Fprintf(out, "%s。口令不保存在任何地方，丢失后无法恢复。\n", contents)
	return nil
}

// envMerge 描述导入时如何处理目标机器的 .env。
type envMerge int

const (
	// envMergeKeep 合并：目标机器已有的变量一律保留（master key、端口这些每台机器
	// 各不相同的启动项不会被别的机器覆盖），只补充包里多出来的变量。
	envMergeKeep envMerge = iota
	// envMergeReplace 用包里的 .env 整份替换。
	envMergeReplace
	// envMergeSkip 不动目标机器的 .env。
	envMergeSkip
)

// configFile 是一份待落盘的配置文件。
type configFile struct {
	path string
	text string
	mode os.FileMode
}

// configImportCommand 解密配置包，预检后写入配置目录。配置包路径可以写在最前面
// （config import FILE --dir PATH），也可以写在选项后面。
func configImportCommand(args []string, stdin io.Reader, out io.Writer) error {
	// Go 的 flag 遇到第一个位置参数就停止解析，所以先把开头的文件名摘出来。
	bundlePath := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		bundlePath, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet("config import", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	dir := flags.String("dir", "", "Directory to write providers.yaml and .env into (default: where providers.yaml is found, else the current directory)")
	dryRun := flags.Bool("dry-run", false, "Show what would be written without changing any file")
	allowMissing := flags.Bool("allow-missing-keys", false, "Treat missing API keys as warnings")
	envMode := flags.String("env", "merge", "How to treat the local .env: merge (keep local values, add missing keys), replace, or skip")
	fromStdin := flags.Bool("passphrase-stdin", false, "Read the passphrase from standard input")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if bundlePath == "" {
		if flags.NArg() != 1 {
			return fmt.Errorf("usage: easygateway config import FILE [--dir PATH] [--dry-run] [--env merge|replace|skip] [--allow-missing-keys] [--passphrase-stdin]")
		}
		bundlePath = flags.Arg(0)
	} else if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	var mode envMerge
	switch *envMode {
	case "merge":
		mode = envMergeKeep
	case "replace":
		mode = envMergeReplace
	case "skip":
		mode = envMergeSkip
	default:
		return fmt.Errorf("invalid --env %q: must be merge, replace or skip", *envMode)
	}
	passphrase, err := readConfigPassphrase(*fromStdin, stdin)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		return err
	}
	bundle, err := configbundle.Decrypt(data, passphrase)
	if err != nil {
		return err
	}
	yamlText, ok := bundle.Files[configProvidersFile]
	if !ok {
		return fmt.Errorf("config bundle has no %s", configProvidersFile)
	}
	cfg, err := provider.ParseProvidersConfig([]byte(yamlText))
	if err != nil {
		return fmt.Errorf("providers.yaml in the bundle is invalid: %w", err)
	}
	bundleEnv, err := godotenv.Parse(strings.NewReader(bundle.Files[configEnvFile]))
	if err != nil {
		return fmt.Errorf(".env in the bundle is invalid: %w", err)
	}
	configDir := resolveConfigDir(*dir)
	providersPath, envPath := filepath.Join(configDir, configProvidersFile), filepath.Join(configDir, configEnvFile)
	localEnvText, err := os.ReadFile(envPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	localEnv, err := godotenv.Parse(strings.NewReader(string(localEnvText)))
	if err != nil {
		return fmt.Errorf("%s is invalid: %w", envPath, err)
	}

	// 决定最终落盘的 .env 与预检用的环境：预检必须按「落盘后的样子」来。合并模式
	// 下本机已有变量优先；跳过模式下 .env 维持本机原样，只能用本机变量预检。
	nextEnvText := string(localEnvText)
	added, keptLocal := []string{}, []string{}
	effective := map[string]string{}
	switch mode {
	case envMergeKeep:
		var lines []string
		lines, added = mergeEnvLines(localEnv, bundleEnv)
		nextEnvText = joinEnvText(string(localEnvText), lines)
		for key, value := range bundleEnv {
			effective[key] = value
		}
		for key, value := range localEnv {
			effective[key] = value
			keptLocal = append(keptLocal, key)
		}
	case envMergeReplace:
		nextEnvText = bundle.Files[configEnvFile]
		effective = bundleEnv
	case envMergeSkip:
		effective = localEnv
	}
	sort.Strings(added)
	sort.Strings(keptLocal)
	provider.SetEnvOverlay(effective)
	report := provider.ValidateProvidersConfig(cfg, provider.ValidationOptions{CheckEnvironment: true, AllowMissingKeys: *allowMissing, ExternalProviders: externalConfigProviders()})
	provider.SetEnvOverlay(nil)

	// 摘要只列名字，不输出任何取值。
	fmt.Fprintf(out, "配置包导出于 %s\n", bundle.ExportedAt.Local().Format("2006-01-02 15:04"))
	for _, p := range cfg.Providers {
		fmt.Fprintf(out, "  provider %s（%s，%d 个模型）\n", p.Name, p.Type, len(p.Models))
	}
	for _, name := range sortedKeys(cfg.Chains) {
		fmt.Fprintf(out, "  链 %s: %s\n", name, strings.Join(cfg.Chains[name], " -> "))
	}
	for _, name := range sortedKeys(cfg.Profiles) {
		fmt.Fprintf(out, "  方案 %s\n", name)
	}
	switch mode {
	case envMergeSkip:
		fmt.Fprintln(out, "  .env：不改动本机文件")
	case envMergeReplace:
		fmt.Fprintf(out, "  .env：整份替换，共 %d 个变量\n", len(bundleEnv))
	default:
		fmt.Fprintf(out, "  .env：合并，新增 %d 个变量，保留本机已有的 %d 个\n", len(added), len(keptLocal))
		for _, key := range added {
			fmt.Fprintf(out, "    + %s\n", key)
		}
	}
	for _, d := range report.Diagnostics {
		fmt.Fprintf(out, "%s %s: %s\n", d.Level, d.Path, d.Message)
	}
	if err := report.Err(); err != nil {
		return fmt.Errorf("config bundle failed preflight; nothing was written: %w", err)
	}
	targets := []configFile{{providersPath, yamlText, 0o644}}
	if mode != envMergeSkip {
		targets = append(targets, configFile{envPath, nextEnvText, 0o600})
	}
	if *dryRun {
		fmt.Fprintln(out, "dry-run：未修改任何文件")
		return nil
	}
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return err
	}
	stamp := time.Now().Format("20060102-150405")
	for _, target := range targets {
		if err := installConfigFile(target, stamp, envPath, out); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, "运行中的网关会在几秒内热加载这些文件；.env 里的端口、master key 等启动项仍需重启才会生效。")
	return nil
}

// installConfigFile 备份已有文件后原子写入新内容。.env 及其备份含密钥，权限一律
// 0600；其他文件沿用已有权限位。
func installConfigFile(target configFile, stamp, envPath string, out io.Writer) error {
	mode := target.mode
	if info, err := os.Stat(target.path); err == nil {
		if target.path != envPath {
			mode = info.Mode().Perm()
		}
		existing, err := os.ReadFile(target.path)
		if err != nil {
			return err
		}
		backup := target.path + ".pre-import-" + stamp + ".bak"
		if err := os.WriteFile(backup, existing, 0o600); err != nil {
			return err
		}
		fmt.Fprintf(out, "原文件备份：%s\n", backup)
	}
	if err := writeConfigFileAtomic(target.path, []byte(target.text), mode); err != nil {
		return err
	}
	fmt.Fprintf(out, "已写入：%s\n", target.path)
	return nil
}

// mergeEnvLines 算出合并模式下要追加到本机 .env 末尾的变量：包里有、本机没有的
// 那些。统一写成 KEY="value" 的双引号形式（godotenv 支持 \n、\" 等转义），不去
// 逐行搬运原文：.env 的多行引号值靠逐行扫描拼不回来，按解析结果重新生成才稳。
func mergeEnvLines(local, bundle map[string]string) (lines, added []string) {
	for _, key := range sortedKeys(bundle) {
		if _, exists := local[key]; exists {
			continue
		}
		lines = append(lines, key+"="+strconv.Quote(bundle[key]))
		added = append(added, key)
	}
	return lines, added
}

// joinEnvText 把追加行接到本机 .env 后面，保证与原内容之间有空行分隔。
func joinEnvText(localText string, lines []string) string {
	if len(lines) == 0 {
		return localText
	}
	var b strings.Builder
	b.WriteString(localText)
	if localText != "" && !strings.HasSuffix(localText, "\n") {
		b.WriteString("\n")
	}
	b.WriteString("\n# 以下变量由 easygateway config import 从配置包补充\n")
	for _, line := range lines {
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

func writeConfigFileAtomic(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".import-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func sortedKeys[V any](mapping map[string]V) []string {
	keys := make([]string, 0, len(mapping))
	for key := range mapping {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
