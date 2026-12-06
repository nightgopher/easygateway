package config

import (
	"os"
	"testing"
)

func TestLoadLegacyMasterKeyAlias(t *testing.T) {
	t.Setenv("EASYGATEWAY_MASTER_KEY", "")
	t.Setenv("LITELLM_MASTER_KEY", "legacy-key")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.MasterKey != "legacy-key" {
		t.Errorf("expected the legacy alias to authenticate, got %q", cfg.MasterKey)
	}
	t.Setenv("EASYGATEWAY_MASTER_KEY", "new-key")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if cfg.MasterKey != "new-key" {
		t.Errorf("expected EASYGATEWAY_MASTER_KEY to win over the alias, got %q", cfg.MasterKey)
	}
}

func TestLoadMissingMasterKey(t *testing.T) {
	os.Unsetenv("EASYGATEWAY_MASTER_KEY")
	os.Unsetenv("LITELLM_MASTER_KEY")
	_, err := Load()
	if err == nil {
		t.Fatal("Expected error for missing LITELLM_MASTER_KEY")
	}
}

// 目录地址：未设置用 models.dev 官方地址；显式留空表示不联网（不能用把空值当成
// 未设置的 getEnv）；设了镜像地址就用镜像。
func TestLoadModelCatalogURL(t *testing.T) {
	t.Setenv("EASYGATEWAY_MASTER_KEY", "k")
	os.Unsetenv("MODEL_CATALOG_URL")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ModelCatalogURL != "https://models.dev/api.json" {
		t.Fatalf("default URL = %q", cfg.ModelCatalogURL)
	}
	t.Setenv("MODEL_CATALOG_URL", "")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ModelCatalogURL != "" {
		t.Fatalf("explicitly empty URL must disable network access, got %q", cfg.ModelCatalogURL)
	}
	t.Setenv("MODEL_CATALOG_URL", "https://mirror.example/api.json")
	t.Setenv("MODEL_CATALOG_PROXY", "direct")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ModelCatalogURL != "https://mirror.example/api.json" || cfg.ModelCatalogProxy != "direct" {
		t.Fatalf("catalog settings = %q / %q", cfg.ModelCatalogURL, cfg.ModelCatalogProxy)
	}
}
