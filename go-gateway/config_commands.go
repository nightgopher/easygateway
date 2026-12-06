package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/joho/godotenv"
	"github.com/nightgopher/easygateway/internal/catalogservice"
	"github.com/nightgopher/easygateway/internal/provider"
)

// These instances are installed by setupDeepVProviders, outside providers.yaml.
func externalConfigProviders() []string {
	return []string{"deepseek-flash", "deepv-glm-5.3-flash", "claude-haiku-5-5", "mimo-v2.6-pro", "copilot"}
}

func checkConfigCommand(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("config check", flag.ContinueOnError)
	path := flags.String("file", "providers.yaml", "Providers YAML path")
	allowMissing := flags.Bool("allow-missing-keys", false, "Report missing API keys as warnings for a partial installation")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	_ = godotenv.Load(filepath.Join(filepath.Dir(*path), ".env"))
	// 与网关进程保持一致：这里也装载目录，catalog 字段写错时 offline 检查同样能看到
	// 警告。只读缓存或内嵌快照，不联网。
	if _, _, err := catalogservice.LoadOffline(filepath.Join(defaultGatewayHome(), catalogservice.CacheFile)); err != nil {
		fmt.Fprintf(out, "warning catalog: %v（模型元数据不会被补全）\n", err)
	}
	defer provider.SetModelCatalog(nil)
	cfg, err := provider.LoadProvidersConfig(*path)
	if err != nil {
		return err
	}
	report := provider.ValidateProvidersConfig(cfg, provider.ValidationOptions{CheckEnvironment: true, AllowMissingKeys: *allowMissing, ExternalProviders: externalConfigProviders()})
	for _, d := range report.Diagnostics {
		fmt.Fprintf(out, "%s %s: %s\n", d.Level, d.Path, d.Message)
	}
	if err := report.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%d providers / %d models / %d chains，全部通过\n", report.Providers, report.Models, report.Chains)
	return err
}

func runConfigCommand(args []string) error {
	usage := "usage: easygateway config <check|export|import> ..."
	if len(args) == 0 {
		return fmt.Errorf("%s", usage)
	}
	switch args[0] {
	case "check":
		return checkConfigCommand(args[1:], os.Stdout)
	case "export":
		return configExportCommand(args[1:], os.Stdin, os.Stdout)
	case "import":
		return configImportCommand(args[1:], os.Stdin, os.Stdout)
	default:
		return fmt.Errorf("%s", usage)
	}
}
