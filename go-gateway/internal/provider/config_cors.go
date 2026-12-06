package provider

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/nightgopher/easygateway/internal/corspolicy"
)

func (r *ConfigReloader) CORSConfig() corspolicy.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.corsPolicy == nil {
		return corspolicy.Config{AllowedOrigins: []string{}}
	}
	return r.corsPolicy.Config()
}

// UpdateCORS validates and stages before writing. Failed validation/build/write
// leaves both the file and live policy untouched. Rename commits the file.
func (r *ConfigReloader) UpdateCORS(origins []string) (corspolicy.Config, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	normalized, err := corspolicy.NormalizeOrigins(origins)
	if err != nil {
		return corspolicy.Config{}, err
	}
	data, err := os.ReadFile(r.path)
	if err != nil {
		return corspolicy.Config{}, err
	}
	cfg, err := parseProvidersConfig(data)
	if err != nil {
		return corspolicy.Config{}, err
	}
	cfg.CORS = corspolicy.Config{AllowedOrigins: normalized}
	candidate, err := r.prepare(cfg)
	if err != nil {
		return corspolicy.Config{}, err
	}
	original := append([]byte(nil), data...)
	// 文本级修改：只重写 allowed_origins 自己的行，注释、空行与其他键一律不动。
	next, err := editYAML(original, func(editor *yamlEditor) error { return editor.setAllowedOrigins(normalized) })
	if err != nil {
		return corspolicy.Config{}, err
	}
	if err := verifyEditedConfig(next, cfg); err != nil {
		return corspolicy.Config{}, err
	}
	current, err := os.ReadFile(r.path)
	if err != nil {
		return corspolicy.Config{}, err
	}
	if !bytes.Equal(current, original) {
		return corspolicy.Config{}, fmt.Errorf("providers.yaml changed while editing; reload and retry")
	}
	if err := writeConfigAtomic(r.path, next); err != nil {
		return corspolicy.Config{}, err
	}
	r.apply(candidate)
	return cfg.CORS, nil
}

func writeConfigAtomic(path string, data []byte) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".providers-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := f.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
